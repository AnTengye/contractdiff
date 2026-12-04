FROM docker.io/library/golang:1.25-alpine AS builder
WORKDIR /src
COPY backend/cmd/docx-converter/main.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /docx-converter main.go

FROM docker.io/library/debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0
RUN apt-get update -o Acquire::Retries=2 \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
        libreoffice-writer=4:26.8.3.1-0+deb13u1 \
        fontconfig=2.15.0-2.3 \
        fonts-arphic-gbsn00lp=2.11-16 \
        fonts-liberation=1:2.1.5-3 \
        fonts-noto-cjk=1:20240730+repack1-1 \
    && rm -rf /var/lib/apt/lists/*

COPY --from=builder /docx-converter /usr/local/bin/docx-converter
ENV HOME=/tmp
USER 65534:65534
HEALTHCHECK --interval=20s --timeout=3s --start-period=5s \
    CMD ["/usr/local/bin/docx-converter", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/docx-converter"]
