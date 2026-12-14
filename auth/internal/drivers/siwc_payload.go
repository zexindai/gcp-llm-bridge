package drivers

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"llm-bridge/auth/internal/config"
	"llm-bridge/auth/internal/oidc"
)

const (
	maxResponsesInputItems = 256
	maxContentParts        = 64
	maxTools               = 128
	maxJSONDepth           = 64
	maxURLLength           = 4096
	maxIncludeItems        = 16
)

var (
	toolNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	includeRe  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	schemeRe   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)
	dataMimeRe = regexp.MustCompile(`^[a-z0-9!#$&^_.+-]+/[a-z0-9!#$&^_.+-]+$`)

	responsesTopKeys = map[string]struct{}{
		"model":               {},
		"input":               {},
		"instructions":        {},
		"store":               {},
		"stream":              {},
		"tools":               {},
		"tool_choice":         {},
		"parallel_tool_calls": {},
		"reasoning":           {},
		"text":                {},
		"include":             {},
		"prompt_cache_key":    {},
	}

	imageMimes = map[string]struct{}{
		"image/png":  {},
		"image/jpeg": {},
		"image/jpg":  {},
		"image/webp": {},
		"image/gif":  {},
	}

	imageDetails = map[string]struct{}{"auto": {}, "low": {}, "high": {}, "original": {}}
	fileDetails  = map[string]struct{}{"auto": {}, "low": {}, "high": {}}

	webSearchTypes     = map[string]struct{}{"web_search": {}, "web_search_preview": {}, "web_search_preview_2025_03_11": {}}
	searchContextSizes = map[string]struct{}{"low": {}, "medium": {}, "high": {}}
	reasoningEfforts   = map[string]struct{}{"none": {}, "minimal": {}, "low": {}, "medium": {}, "high": {}, "xhigh": {}, "max": {}}
	reasoningSummaries = map[string]struct{}{"auto": {}, "concise": {}, "detailed": {}}
	textVerbosities    = map[string]struct{}{"low": {}, "medium": {}, "high": {}}

	unsupportedIncludePrefixes = []string{
		"file_search_call.",
		"code_interpreter_call.",
		"computer_call.",
		"image_generation_call.",
		"mcp_call.",
	}
)

type validatedResponses struct {
	Model        string
	UpstreamBody map[string]any
	ClientStream bool
}

func validateResponsesPayload(raw []byte, maxTextChars int) (*validatedResponses, error) {
	if err := config.ValidateJSONNoDuplicateKeys(raw); err != nil {
		return nil, oidc.NewFailure("invalid_request")
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var fields map[string]any
	if err := dec.Decode(&fields); err != nil || fields == nil {
		return nil, oidc.NewFailure("invalid_request")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, oidc.NewFailure("invalid_request")
	}

	if _, ok := fields["model"]; !ok {
		return nil, oidc.NewFailure("invalid_request")
	}
	if _, ok := fields["input"]; !ok {
		return nil, oidc.NewFailure("invalid_request")
	}
	for k := range fields {
		if _, allowed := responsesTopKeys[k]; !allowed {
			return nil, oidc.NewFailure("invalid_request")
		}
	}

	model, ok := fields["model"].(string)
	if !ok || !isModelSlug(model) {
		return nil, oidc.NewFailure("invalid_request")
	}

	if storeRaw, hasStore := fields["store"]; hasStore {
		b, isBool := storeRaw.(bool)
		if !isBool || b {
			return nil, oidc.NewFailure("invalid_request")
		}
	}

	clientStream := false
	if streamRaw, hasStream := fields["stream"]; hasStream {
		b, isBool := streamRaw.(bool)
		if !isBool {
			return nil, oidc.NewFailure("invalid_request")
		}
		clientStream = b
	}

	totalChars := 0
	upstreamBody := map[string]any{"model": model}

	if instrRaw, hasInstr := fields["instructions"]; hasInstr && instrRaw != nil {
		instr, ok := instrRaw.(string)
		if !ok || !isNonemptyText(instr) {
			return nil, oidc.NewFailure("invalid_request")
		}
		totalChars += utf8.RuneCountInString(instr)
		if totalChars > maxTextChars {
			return nil, oidc.NewFailure("payload_too_large")
		}
		upstreamBody["instructions"] = instr
	}

	rawInput, ok := fields["input"].([]any)
	if !ok || len(rawInput) < 1 || len(rawInput) > maxResponsesInputItems {
		return nil, oidc.NewFailure("invalid_request")
	}

	sanitizedInput := make([]any, 0, len(rawInput))
	for _, rawItem := range rawInput {
		itemOut, chars, err := validateResponsesItem(rawItem)
		if err != nil {
			return nil, err
		}
		totalChars += chars
		if totalChars > maxTextChars {
			return nil, oidc.NewFailure("payload_too_large")
		}
		sanitizedInput = append(sanitizedInput, itemOut)
	}
	upstreamBody["input"] = sanitizedInput

	if toolsRaw, hasTools := fields["tools"]; hasTools && toolsRaw != nil {
		toolsList, ok := toolsRaw.([]any)
		if !ok || len(toolsList) > maxTools {
			return nil, oidc.NewFailure("invalid_request")
		}
		if len(toolsList) > 0 {
			outTools := make([]any, 0, len(toolsList))
			for _, t := range toolsList {
				sanitized, err := validateTool(t, false)
				if err != nil {
					return nil, err
				}
				outTools = append(outTools, sanitized)
			}
			upstreamBody["tools"] = outTools
		}
	}

	if tcRaw, hasTC := fields["tool_choice"]; hasTC && tcRaw != nil {
		tcOut, err := validateToolChoice(tcRaw)
		if err != nil {
			return nil, err
		}
		upstreamBody["tool_choice"] = tcOut
	}

	if ptcRaw, hasPTC := fields["parallel_tool_calls"]; hasPTC && ptcRaw != nil {
		b, ok := ptcRaw.(bool)
		if !ok {
			return nil, oidc.NewFailure("invalid_request")
		}
		upstreamBody["parallel_tool_calls"] = b
	}

	if rRaw, hasR := fields["reasoning"]; hasR && rRaw != nil {
		rOut, err := validateReasoning(rRaw)
		if err != nil {
			return nil, err
		}
		if len(rOut) > 0 {
			upstreamBody["reasoning"] = rOut
		}
	}

	if tRaw, hasT := fields["text"]; hasT && tRaw != nil {
		tOut, err := validateTextConfig(tRaw)
		if err != nil {
			return nil, err
		}
		if len(tOut) > 0 {
			upstreamBody["text"] = tOut
		}
	}

	if incRaw, hasInc := fields["include"]; hasInc && incRaw != nil {
		incList, ok := incRaw.([]any)
		if !ok || len(incList) > maxIncludeItems {
			return nil, oidc.NewFailure("invalid_request")
		}
		cleaned := make([]string, 0, len(incList))
		for _, entryRaw := range incList {
			entry, ok := entryRaw.(string)
			if !ok || !includeRe.MatchString(entry) || entry == "message.output_text.logprobs" {
				return nil, oidc.NewFailure("invalid_request")
			}
			for _, pref := range unsupportedIncludePrefixes {
				if strings.HasPrefix(entry, pref) {
					return nil, oidc.NewFailure("invalid_request")
				}
			}
			cleaned = append(cleaned, entry)
		}
		if len(cleaned) > 0 {
			upstreamBody["include"] = cleaned
		}
	}

	if ckRaw, hasCK := fields["prompt_cache_key"]; hasCK && ckRaw != nil {
		ck, ok := ckRaw.(string)
		if !ok || !isNonemptyText(ck) || utf8.RuneCountInString(ck) > 128 {
			return nil, oidc.NewFailure("invalid_request")
		}
		upstreamBody["prompt_cache_key"] = ck
	}

	upstreamBody["store"] = false
	upstreamBody["stream"] = true
	return &validatedResponses{
		Model:        model,
		UpstreamBody: upstreamBody,
		ClientStream: clientStream,
	}, nil
}

func isModelSlug(s string) bool {
	return len(s) >= 1 && len(s) <= 128 && oidc.IsToken(s)
}

func isNonemptyText(s string) bool {
	return strings.TrimSpace(s) != "" && !strings.ContainsRune(s, '\x00')
}

func isCleanStr(s string, maxRunes int) bool {
	if strings.ContainsRune(s, '\x00') {
		return false
	}
	if maxRunes >= 0 && utf8.RuneCountInString(s) > maxRunes {
		return false
	}
	return true
}

func checkJSONValue(v any, depth int) error {
	if depth > maxJSONDepth {
		return oidc.NewFailure("invalid_request")
	}
	switch x := v.(type) {
	case nil, bool:
		return nil
	case json.Number:
		f, err := x.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return oidc.NewFailure("invalid_request")
		}
		return nil
	case string:
		if strings.ContainsRune(x, '\x00') {
			return oidc.NewFailure("invalid_request")
		}
		return nil
	case []any:
		for _, item := range x {
			if err := checkJSONValue(item, depth+1); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		for k, item := range x {
			if strings.ContainsRune(k, '\x00') {
				return oidc.NewFailure("invalid_request")
			}
			if err := checkJSONValue(item, depth+1); err != nil {
				return err
			}
		}
		return nil
	default:
		return oidc.NewFailure("invalid_request")
	}
}

func validateHTTPSURL(raw any) (string, error) {
	s, ok := raw.(string)
	if !ok || len(s) < 1 || len(s) > maxURLLength || strings.ContainsRune(s, '\x00') {
		return "", oidc.NewFailure("invalid_request")
	}
	for _, r := range s {
		if unicode.IsSpace(r) || r < 32 || r == 127 {
			return "", oidc.NewFailure("invalid_request")
		}
	}
	u, err := url.Parse(s)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" || u.User != nil {
		return "", oidc.NewFailure("invalid_request")
	}
	return s, nil
}

func validateBase64Nonempty(payload string) error {
	if payload == "" {
		return oidc.NewFailure("invalid_request")
	}
	for _, r := range payload {
		if unicode.IsSpace(r) {
			return oidc.NewFailure("invalid_request")
		}
	}
	decoded, err := base64.StdEncoding.DecodeString(payload)
	if err != nil || len(decoded) == 0 {
		return oidc.NewFailure("invalid_request")
	}
	return nil
}

func validateImageURL(raw any) (string, error) {
	s, ok := raw.(string)
	if !ok || s == "" || strings.ContainsRune(s, '\x00') {
		return "", oidc.NewFailure("invalid_request")
	}
	if len(s) >= 5 && strings.EqualFold(s[:5], "data:") {
		for _, r := range s {
			if unicode.IsSpace(r) || r < 32 {
				return "", oidc.NewFailure("invalid_request")
			}
		}
		header, b64, hasSep := strings.Cut(s, ",")
		if !hasSep || !strings.HasSuffix(strings.ToLower(header), ";base64") {
			return "", oidc.NewFailure("invalid_request")
		}
		mime := strings.ToLower(header[5 : len(header)-7])
		if _, ok := imageMimes[mime]; !ok {
			return "", oidc.NewFailure("invalid_request")
		}
		if err := validateBase64Nonempty(b64); err != nil {
			return "", err
		}
		return s, nil
	}
	return validateHTTPSURL(s)
}

func validateFileData(raw any) (string, error) {
	s, ok := raw.(string)
	if !ok || s == "" || strings.ContainsRune(s, '\x00') {
		return "", oidc.NewFailure("invalid_request")
	}
	if len(s) >= 5 && strings.EqualFold(s[:5], "data:") {
		for _, r := range s {
			if unicode.IsSpace(r) || r < 32 {
				return "", oidc.NewFailure("invalid_request")
			}
		}
		header, b64, hasSep := strings.Cut(s, ",")
		if !hasSep || !strings.HasSuffix(strings.ToLower(header), ";base64") {
			return "", oidc.NewFailure("invalid_request")
		}
		mime := strings.ToLower(header[5 : len(header)-7])
		if !dataMimeRe.MatchString(mime) || strings.HasPrefix(mime, "audio/") || strings.HasPrefix(mime, "video/") {
			return "", oidc.NewFailure("invalid_request")
		}
		if err := validateBase64Nonempty(b64); err != nil {
			return "", err
		}
		return s, nil
	}
	if strings.Contains(s, "://") || schemeRe.MatchString(s) {
		return "", oidc.NewFailure("invalid_request")
	}
	if err := validateBase64Nonempty(s); err != nil {
		return "", err
	}
	return s, nil
}

func validateContentPart(raw any, role string, allowRefusal bool) (map[string]any, int, error) {
	part, ok := raw.(map[string]any)
	if !ok {
		return nil, 0, oidc.NewFailure("invalid_request")
	}
	partType, ok := part["type"].(string)
	if !ok {
		return nil, 0, oidc.NewFailure("invalid_request")
	}

	switch partType {
	case "input_text":
		if (role != "user" && role != "developer" && role != "tool") || len(part) != 2 {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		text, ok := part["text"].(string)
		if !ok || !isNonemptyText(text) {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		return map[string]any{"type": "input_text", "text": text}, utf8.RuneCountInString(text), nil

	case "output_text":
		if role != "assistant" {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		if _, hasText := part["text"]; !hasText || !keysSubset(part, "type", "text", "annotations", "logprobs") {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		text, ok := part["text"].(string)
		if !ok || !isCleanStr(text, -1) {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		out := map[string]any{"type": "output_text", "text": text}
		for _, extraKey := range []string{"annotations", "logprobs"} {
			if v, ok := part[extraKey]; ok && v != nil {
				arr, isArr := v.([]any)
				if !isArr {
					return nil, 0, oidc.NewFailure("invalid_request")
				}
				if err := checkJSONValue(arr, 0); err != nil {
					return nil, 0, err
				}
				out[extraKey] = arr
			}
		}
		return out, utf8.RuneCountInString(text), nil

	case "refusal":
		if !allowRefusal || role != "assistant" || len(part) != 2 {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		refusal, ok := part["refusal"].(string)
		if !ok || !isNonemptyText(refusal) {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		return map[string]any{"type": "refusal", "refusal": refusal}, utf8.RuneCountInString(refusal), nil

	case "input_image":
		if role != "user" && role != "tool" {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		if _, hasFileID := part["file_id"]; hasFileID {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		if _, hasImg := part["image_url"]; !hasImg || !keysSubset(part, "type", "image_url", "detail") {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		imgURL, err := validateImageURL(part["image_url"])
		if err != nil {
			return nil, 0, err
		}
		out := map[string]any{"type": "input_image", "image_url": imgURL}
		if dRaw, hasD := part["detail"]; hasD && dRaw != nil {
			d, ok := dRaw.(string)
			if !ok {
				return nil, 0, oidc.NewFailure("invalid_request")
			}
			if _, valid := imageDetails[d]; !valid {
				return nil, 0, oidc.NewFailure("invalid_request")
			}
			out["detail"] = d
		}
		return out, 0, nil

	case "input_file":
		if role != "user" && role != "tool" {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		if _, hasFileID := part["file_id"]; hasFileID {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		if !keysSubset(part, "type", "file_data", "file_url", "filename", "detail") {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		fdRaw, hasData := part["file_data"]
		fuRaw, hasURL := part["file_url"]
		hasDataVal := hasData && fdRaw != nil
		hasURLVal := hasURL && fuRaw != nil
		if hasDataVal == hasURLVal {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		out := map[string]any{"type": "input_file"}
		if hasDataVal {
			fd, err := validateFileData(fdRaw)
			if err != nil {
				return nil, 0, err
			}
			out["file_data"] = fd
		} else {
			fu, err := validateHTTPSURL(fuRaw)
			if err != nil {
				return nil, 0, err
			}
			out["file_url"] = fu
		}
		if fnRaw, hasFn := part["filename"]; hasFn && fnRaw != nil {
			fn, ok := fnRaw.(string)
			if !ok || !isNonemptyText(fn) || utf8.RuneCountInString(fn) > 255 || strings.ContainsAny(fn, "/\\") {
				return nil, 0, oidc.NewFailure("invalid_request")
			}
			out["filename"] = fn
		}
		if dRaw, hasD := part["detail"]; hasD && dRaw != nil {
			d, ok := dRaw.(string)
			if !ok {
				return nil, 0, oidc.NewFailure("invalid_request")
			}
			if _, valid := fileDetails[d]; !valid {
				return nil, 0, oidc.NewFailure("invalid_request")
			}
			out["detail"] = d
		}
		return out, 0, nil

	default:
		return nil, 0, oidc.NewFailure("invalid_request")
	}
}

func validateContentParts(raw any, role string, allowRefusal bool) ([]any, int, error) {
	arr, ok := raw.([]any)
	if !ok || len(arr) < 1 || len(arr) > maxContentParts {
		return nil, 0, oidc.NewFailure("invalid_request")
	}
	parts := make([]any, 0, len(arr))
	chars := 0
	for _, item := range arr {
		p, n, err := validateContentPart(item, role, allowRefusal)
		if err != nil {
			return nil, 0, err
		}
		parts = append(parts, p)
		chars += n
	}
	return parts, chars, nil
}

func validateResponsesItem(raw any) (map[string]any, int, error) {
	item, ok := raw.(map[string]any)
	if !ok {
		return nil, 0, oidc.NewFailure("invalid_request")
	}
	itemType := "message"
	if rawType, hasType := item["type"]; hasType {
		s, isStr := rawType.(string)
		if !isStr {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		itemType = s
	}

	switch itemType {
	case "message":
		role, ok := item["role"].(string)
		if !ok || (role != "user" && role != "assistant" && role != "developer") {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		rawContent, hasContent := item["content"]
		if !hasContent {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		if role == "assistant" {
			if !keysSubset(item, "type", "role", "content", "id", "status", "phase") {
				return nil, 0, oidc.NewFailure("invalid_request")
			}
		} else if !keysSubset(item, "type", "role", "content", "id", "status") {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		var contentOut any
		var chars int
		if s, isStr := rawContent.(string); isStr {
			if !isNonemptyText(s) {
				return nil, 0, oidc.NewFailure("invalid_request")
			}
			contentOut = s
			chars = utf8.RuneCountInString(s)
		} else {
			parts, n, err := validateContentParts(rawContent, role, true)
			if err != nil {
				return nil, 0, err
			}
			contentOut = parts
			chars = n
		}
		out := map[string]any{"role": role, "content": contentOut}
		if _, hasType := item["type"]; hasType {
			out["type"] = "message"
		}
		if err := copyOptionalMeta(item, out, "id", "status"); err != nil {
			return nil, 0, err
		}
		if phaseRaw, hasPhase := item["phase"]; hasPhase && phaseRaw != nil {
			phase, ok := phaseRaw.(string)
			if !ok || !isNonemptyText(phase) || utf8.RuneCountInString(phase) > 64 {
				return nil, 0, oidc.NewFailure("invalid_request")
			}
			out["phase"] = phase
		}
		return out, chars, nil

	case "function_call", "custom_tool_call":
		bodyKey := "arguments"
		if itemType == "custom_tool_call" {
			bodyKey = "input"
		}
		if !keysSubset(item, "type", "call_id", "name", bodyKey, "id", "status", "namespace") {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		callID, ok1 := item["call_id"].(string)
		name, ok2 := item["name"].(string)
		payload, ok3 := item[bodyKey].(string)
		if !ok1 || !ok2 || !ok3 || !isNonemptyText(callID) || utf8.RuneCountInString(callID) > 256 ||
			!toolNameRe.MatchString(name) || !isCleanStr(payload, -1) {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		out := map[string]any{"type": itemType, "call_id": callID, "name": name, bodyKey: payload}
		if nsRaw, hasNS := item["namespace"]; hasNS && nsRaw != nil {
			ns, ok := nsRaw.(string)
			if !ok || !toolNameRe.MatchString(ns) {
				return nil, 0, oidc.NewFailure("invalid_request")
			}
			out["namespace"] = ns
		}
		if err := copyOptionalMeta(item, out, "id", "status"); err != nil {
			return nil, 0, err
		}
		return out, utf8.RuneCountInString(payload), nil

	case "function_call_output", "custom_tool_call_output":
		if !keysSubset(item, "type", "call_id", "output", "id", "status") {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		callID, ok := item["call_id"].(string)
		rawOutput, hasOutput := item["output"]
		if !ok || !hasOutput || !isNonemptyText(callID) || utf8.RuneCountInString(callID) > 256 {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		var outVal any
		var chars int
		if s, isStr := rawOutput.(string); isStr {
			if !isCleanStr(s, -1) {
				return nil, 0, oidc.NewFailure("invalid_request")
			}
			outVal = s
			chars = utf8.RuneCountInString(s)
		} else {
			parts, n, err := validateContentParts(rawOutput, "tool", false)
			if err != nil {
				return nil, 0, err
			}
			outVal = parts
			chars = n
		}
		out := map[string]any{"type": itemType, "call_id": callID, "output": outVal}
		if err := copyOptionalMeta(item, out, "id", "status"); err != nil {
			return nil, 0, err
		}
		return out, chars, nil

	case "reasoning":
		if !keysSubset(item, "type", "id", "status", "summary", "content", "encrypted_content") {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		out := map[string]any{"type": "reasoning"}
		if err := copyOptionalMeta(item, out, "id", "status"); err != nil {
			return nil, 0, err
		}
		hasState := false
		chars := 0
		for _, listKey := range []string{"summary", "content"} {
			if rawList, ok := item[listKey]; ok && rawList != nil {
				arr, isArr := rawList.([]any)
				if !isArr {
					return nil, 0, oidc.NewFailure("invalid_request")
				}
				for _, entryRaw := range arr {
					entry, isObj := entryRaw.(map[string]any)
					if !isObj {
						return nil, 0, oidc.NewFailure("invalid_request")
					}
					if err := checkJSONValue(entry, 0); err != nil {
						return nil, 0, err
					}
					if text, ok := entry["text"].(string); ok {
						chars += utf8.RuneCountInString(text)
					}
				}
				out[listKey] = arr
				hasState = true
			}
		}
		if encRaw, hasEnc := item["encrypted_content"]; hasEnc && encRaw != nil {
			enc, ok := encRaw.(string)
			if !ok || !isNonemptyText(enc) {
				return nil, 0, oidc.NewFailure("invalid_request")
			}
			out["encrypted_content"] = enc
			hasState = true
		}
		if !hasState {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		return out, chars, nil

	case "web_search_call":
		if !keysSubset(item, "type", "id", "status", "action") {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		out := map[string]any{"type": "web_search_call"}
		if err := copyOptionalMeta(item, out, "id", "status"); err != nil {
			return nil, 0, err
		}
		if actRaw, hasAct := item["action"]; hasAct && actRaw != nil {
			act, ok := actRaw.(map[string]any)
			if !ok {
				return nil, 0, oidc.NewFailure("invalid_request")
			}
			if err := checkJSONValue(act, 0); err != nil {
				return nil, 0, err
			}
			out["action"] = act
		}
		return out, 0, nil

	case "additional_tools":
		if !keysSubset(item, "type", "role", "tools") {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		rawTools, hasTools := item["tools"].([]any)
		if !hasTools || len(rawTools) < 1 || len(rawTools) > maxTools {
			return nil, 0, oidc.NewFailure("invalid_request")
		}
		out := map[string]any{"type": "additional_tools"}
		if roleRaw, hasRole := item["role"]; hasRole && roleRaw != nil {
			if role, ok := roleRaw.(string); !ok || role != "developer" {
				return nil, 0, oidc.NewFailure("invalid_request")
			}
			out["role"] = "developer"
		}
		sanitizedTools := make([]any, 0, len(rawTools))
		for _, t := range rawTools {
			st, err := validateTool(t, true)
			if err != nil {
				return nil, 0, err
			}
			sanitizedTools = append(sanitizedTools, st)
		}
		out["tools"] = sanitizedTools
		return out, 0, nil

	default:
		return nil, 0, oidc.NewFailure("invalid_request")
	}
}

func validateTool(raw any, nested bool) (map[string]any, error) {
	tool, ok := raw.(map[string]any)
	if !ok {
		return nil, oidc.NewFailure("invalid_request")
	}
	toolType, ok := tool["type"].(string)
	if !ok {
		return nil, oidc.NewFailure("invalid_request")
	}
	if _, isWS := webSearchTypes[toolType]; isWS {
		if nested {
			return nil, oidc.NewFailure("invalid_request")
		}
		return validateWebSearchTool(tool, toolType)
	}

	switch toolType {
	case "function":
		if !keysSubset(tool, "type", "name", "description", "parameters", "strict", "defer_loading") {
			return nil, oidc.NewFailure("invalid_request")
		}
		name, ok := tool["name"].(string)
		if !ok || !toolNameRe.MatchString(name) {
			return nil, oidc.NewFailure("invalid_request")
		}
		out := map[string]any{"type": "function", "name": name}
		if dRaw, hasD := tool["description"]; hasD && dRaw != nil {
			d, ok := dRaw.(string)
			if !ok || !isCleanStr(d, -1) {
				return nil, oidc.NewFailure("invalid_request")
			}
			out["description"] = d
		}
		if pRaw, hasP := tool["parameters"]; hasP && pRaw != nil {
			p, ok := pRaw.(map[string]any)
			if !ok {
				return nil, oidc.NewFailure("invalid_request")
			}
			if err := checkJSONValue(p, 0); err != nil {
				return nil, err
			}
			out["parameters"] = p
		}
		for _, bk := range []string{"strict", "defer_loading"} {
			if v, ok := tool[bk]; ok && v != nil {
				b, isBool := v.(bool)
				if !isBool {
					return nil, oidc.NewFailure("invalid_request")
				}
				out[bk] = b
			}
		}
		return out, nil

	case "custom":
		if !keysSubset(tool, "type", "name", "description", "format", "defer_loading") {
			return nil, oidc.NewFailure("invalid_request")
		}
		name, ok := tool["name"].(string)
		if !ok || !toolNameRe.MatchString(name) {
			return nil, oidc.NewFailure("invalid_request")
		}
		out := map[string]any{"type": "custom", "name": name}
		if dRaw, hasD := tool["description"]; hasD && dRaw != nil {
			d, ok := dRaw.(string)
			if !ok || !isCleanStr(d, -1) {
				return nil, oidc.NewFailure("invalid_request")
			}
			out["description"] = d
		}
		if fRaw, hasF := tool["format"]; hasF && fRaw != nil {
			f, ok := fRaw.(map[string]any)
			if !ok {
				return nil, oidc.NewFailure("invalid_request")
			}
			if err := checkJSONValue(f, 0); err != nil {
				return nil, err
			}
			out["format"] = f
		}
		if v, ok := tool["defer_loading"]; ok && v != nil {
			b, isBool := v.(bool)
			if !isBool {
				return nil, oidc.NewFailure("invalid_request")
			}
			out["defer_loading"] = b
		}
		return out, nil

	case "namespace":
		if nested || !keysSubset(tool, "type", "name", "description", "tools") {
			return nil, oidc.NewFailure("invalid_request")
		}
		name, ok := tool["name"].(string)
		children, ok2 := tool["tools"].([]any)
		if !ok || !ok2 || !toolNameRe.MatchString(name) || len(children) < 1 || len(children) > maxTools {
			return nil, oidc.NewFailure("invalid_request")
		}
		outChildren := make([]any, 0, len(children))
		for _, ch := range children {
			sc, err := validateTool(ch, true)
			if err != nil {
				return nil, err
			}
			outChildren = append(outChildren, sc)
		}
		out := map[string]any{"type": "namespace", "name": name, "tools": outChildren}
		if dRaw, hasD := tool["description"]; hasD && dRaw != nil {
			d, ok := dRaw.(string)
			if !ok || !isCleanStr(d, -1) {
				return nil, oidc.NewFailure("invalid_request")
			}
			out["description"] = d
		}
		return out, nil

	default:
		return nil, oidc.NewFailure("invalid_request")
	}
}

func validateWebSearchTool(tool map[string]any, toolType string) (map[string]any, error) {
	if !keysSubset(tool, "type", "search_context_size", "user_location", "filters", "external_web_access") {
		return nil, oidc.NewFailure("invalid_request")
	}
	out := map[string]any{"type": toolType}
	if sRaw, hasS := tool["search_context_size"]; hasS && sRaw != nil {
		s, ok := sRaw.(string)
		if !ok {
			return nil, oidc.NewFailure("invalid_request")
		}
		if _, valid := searchContextSizes[s]; !valid {
			return nil, oidc.NewFailure("invalid_request")
		}
		out["search_context_size"] = s
	}
	if eRaw, hasE := tool["external_web_access"]; hasE && eRaw != nil {
		b, ok := eRaw.(bool)
		if !ok {
			return nil, oidc.NewFailure("invalid_request")
		}
		out["external_web_access"] = b
	}
	for _, objKey := range []string{"user_location", "filters"} {
		if v, ok := tool[objKey]; ok && v != nil {
			obj, isObj := v.(map[string]any)
			if !isObj {
				return nil, oidc.NewFailure("invalid_request")
			}
			if err := checkJSONValue(obj, 0); err != nil {
				return nil, err
			}
			out[objKey] = obj
		}
	}
	return out, nil
}

func validateToolRef(raw any) (map[string]any, error) {
	ref, ok := raw.(map[string]any)
	if !ok {
		return nil, oidc.NewFailure("invalid_request")
	}
	rtype, ok := ref["type"].(string)
	if !ok {
		return nil, oidc.NewFailure("invalid_request")
	}
	if _, isWS := webSearchTypes[rtype]; isWS {
		if len(ref) != 1 {
			return nil, oidc.NewFailure("invalid_request")
		}
		return map[string]any{"type": rtype}, nil
	}
	if rtype == "function" || rtype == "custom" {
		if !keysSubset(ref, "type", "name", "namespace") {
			return nil, oidc.NewFailure("invalid_request")
		}
		name, ok := ref["name"].(string)
		if !ok || !toolNameRe.MatchString(name) {
			return nil, oidc.NewFailure("invalid_request")
		}
		out := map[string]any{"type": rtype, "name": name}
		if nsRaw, hasNS := ref["namespace"]; hasNS && nsRaw != nil {
			ns, ok := nsRaw.(string)
			if !ok || !toolNameRe.MatchString(ns) {
				return nil, oidc.NewFailure("invalid_request")
			}
			out["namespace"] = ns
		}
		return out, nil
	}
	return nil, oidc.NewFailure("invalid_request")
}

func validateToolChoice(raw any) (any, error) {
	if s, isStr := raw.(string); isStr {
		if s != "none" && s != "auto" && s != "required" {
			return nil, oidc.NewFailure("invalid_request")
		}
		return s, nil
	}
	choice, ok := raw.(map[string]any)
	if !ok {
		return nil, oidc.NewFailure("invalid_request")
	}
	ctype, ok := choice["type"].(string)
	if !ok {
		return nil, oidc.NewFailure("invalid_request")
	}
	if ctype == "allowed_tools" {
		if !keysSubset(choice, "type", "mode", "tools") {
			return nil, oidc.NewFailure("invalid_request")
		}
		mode, ok1 := choice["mode"].(string)
		tools, ok2 := choice["tools"].([]any)
		if !ok1 || !ok2 || (mode != "auto" && mode != "required") || len(tools) < 1 || len(tools) > maxTools {
			return nil, oidc.NewFailure("invalid_request")
		}
		outTools := make([]any, 0, len(tools))
		for _, item := range tools {
			tr, err := validateToolRef(item)
			if err != nil {
				return nil, err
			}
			outTools = append(outTools, tr)
		}
		return map[string]any{"type": "allowed_tools", "mode": mode, "tools": outTools}, nil
	}
	return validateToolRef(choice)
}

func validateReasoning(raw any) (map[string]any, error) {
	obj, ok := raw.(map[string]any)
	if !ok || !keysSubset(obj, "effort", "summary", "generate_summary") {
		return nil, oidc.NewFailure("invalid_request")
	}
	out := make(map[string]any)
	if eRaw, hasE := obj["effort"]; hasE && eRaw != nil {
		e, ok := eRaw.(string)
		if !ok {
			return nil, oidc.NewFailure("invalid_request")
		}
		if _, valid := reasoningEfforts[e]; !valid {
			return nil, oidc.NewFailure("invalid_request")
		}
		out["effort"] = e
	}
	for _, k := range []string{"summary", "generate_summary"} {
		if v, has := obj[k]; has && v != nil {
			s, ok := v.(string)
			if !ok {
				return nil, oidc.NewFailure("invalid_request")
			}
			if _, valid := reasoningSummaries[s]; !valid {
				return nil, oidc.NewFailure("invalid_request")
			}
			out[k] = s
		}
	}
	return out, nil
}

func validateTextConfig(raw any) (map[string]any, error) {
	obj, ok := raw.(map[string]any)
	if !ok || !keysSubset(obj, "format", "verbosity") {
		return nil, oidc.NewFailure("invalid_request")
	}
	out := make(map[string]any)
	if vRaw, hasV := obj["verbosity"]; hasV && vRaw != nil {
		v, ok := vRaw.(string)
		if !ok {
			return nil, oidc.NewFailure("invalid_request")
		}
		if _, valid := textVerbosities[v]; !valid {
			return nil, oidc.NewFailure("invalid_request")
		}
		out["verbosity"] = v
	}
	if fRaw, hasF := obj["format"]; hasF && fRaw != nil {
		f, ok := fRaw.(map[string]any)
		if !ok {
			return nil, oidc.NewFailure("invalid_request")
		}
		ftype, ok := f["type"].(string)
		if !ok {
			return nil, oidc.NewFailure("invalid_request")
		}
		switch ftype {
		case "text", "json_object":
			if len(f) != 1 {
				return nil, oidc.NewFailure("invalid_request")
			}
			out["format"] = map[string]any{"type": ftype}
		case "json_schema":
			if !keysSubset(f, "type", "name", "schema", "description", "strict") {
				return nil, oidc.NewFailure("invalid_request")
			}
			name, ok1 := f["name"].(string)
			schema, ok2 := f["schema"].(map[string]any)
			if !ok1 || !ok2 || !isNonemptyText(name) || utf8.RuneCountInString(name) > 128 {
				return nil, oidc.NewFailure("invalid_request")
			}
			if err := checkJSONValue(schema, 0); err != nil {
				return nil, err
			}
			fmtOut := map[string]any{"type": "json_schema", "name": name, "schema": schema}
			if dRaw, hasD := f["description"]; hasD && dRaw != nil {
				d, ok := dRaw.(string)
				if !ok || !isCleanStr(d, -1) {
					return nil, oidc.NewFailure("invalid_request")
				}
				fmtOut["description"] = d
			}
			if sRaw, hasS := f["strict"]; hasS && sRaw != nil {
				b, ok := sRaw.(bool)
				if !ok {
					return nil, oidc.NewFailure("invalid_request")
				}
				fmtOut["strict"] = b
			}
			out["format"] = fmtOut
		default:
			return nil, oidc.NewFailure("invalid_request")
		}
	}
	return out, nil
}

func copyOptionalMeta(item, out map[string]any, keys ...string) error {
	for _, k := range keys {
		if raw, has := item[k]; has && raw != nil {
			s, ok := raw.(string)
			if !ok || !isNonemptyText(s) || utf8.RuneCountInString(s) > 256 {
				return oidc.NewFailure("invalid_request")
			}
			out[k] = s
		}
	}
	return nil
}

func keysSubset(m map[string]any, allowed ...string) bool {
	for k := range m {
		found := false
		for _, a := range allowed {
			if k == a {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func parseStrictContentLength(vals []string) (int64, bool) {
	if len(vals) != 1 {
		return 0, false
	}
	s := strings.TrimSpace(vals[0])
	if s == "" || len(s) > 10 {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	if len(s) > 1 && s[0] == '0' {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && n >= 0
}
