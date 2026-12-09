FROM golang:1.26 AS builder
WORKDIR /workspace
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# GOARCH deliberately unset: the runtime base below (distroless/static) is a
# multi-arch index, and leaving GOARCH unset makes `go build` emit the build
# platform's arch (BUILDPLATFORM under buildx, host arch under plain
# `docker build`). Hardcoding `amd64` here silently cross-compiled an x86-64
# binary into whichever arch the index resolved — green image build, runtime
# `exec format error` on arm64 nodes. Matches backend-log/Dockerfile.operations.
RUN CGO_ENABLED=0 GOOS=linux go build -a -o gpucast .

FROM gcr.io/distroless/static:nonroot
COPY --from=builder /workspace/gpucast /usr/local/bin/gpucast
USER 65532:65532
EXPOSE 9400
ENTRYPOINT ["gpucast"]
