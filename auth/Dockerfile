FROM golang:1.24-bookworm AS builder
WORKDIR /src
COPY auth/go.mod ./
COPY auth/cmd ./cmd
COPY auth/internal ./internal
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/llm-bridge-auth ./cmd/llm-bridge-auth
RUN mkdir -p /rootfs/var/lib/llm-bridge-auth /rootfs/run/llm-bridge-auth /rootfs/run/llm-bridge-auth-admin /rootfs/app/config \
    && chown -R 10001:10001 /rootfs/var/lib/llm-bridge-auth /rootfs/run/llm-bridge-auth /rootfs/run/llm-bridge-auth-admin \
    && chmod 0700 /rootfs/var/lib/llm-bridge-auth /rootfs/run/llm-bridge-auth-admin \
    && chmod 0750 /rootfs/run/llm-bridge-auth \
    && chmod 0755 /rootfs/app /rootfs/app/config

FROM gcr.io/distroless/static-debian12:nonroot
LABEL org.opencontainers.image.licenses="MIT"
COPY --from=builder /rootfs/var/lib/ /var/lib/
COPY --from=builder /rootfs/run/ /run/
COPY --from=builder /rootfs/app/ /app/
COPY --from=builder --chown=0:0 --chmod=0555 /out/llm-bridge-auth /usr/local/bin/llm-bridge-auth
USER 10001:10001
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
  CMD ["/usr/local/bin/llm-bridge-auth", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/llm-bridge-auth"]
CMD ["serve"]
