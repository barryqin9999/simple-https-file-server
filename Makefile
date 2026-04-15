# File Server Makefile
# Simplifies building and running the file server

.PHONY: all build run clean test cert help

# Default target
all: build

# Build for current platform
build:
	@echo "🔨 Building file server..."
	CGO_ENABLED=0 go build -o fileserver main.go
	@echo "✅ Build complete: ./fileserver"

# Build for Linux amd64 (production)
build-linux:
	@echo "🔨 Building for Linux amd64..."
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o fileserver main.go
	@echo "✅ Build complete: ./fileserver"

# Build with optimizations (smaller binary)
build-release:
	@echo "🔨 Building optimized release..."
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o fileserver main.go
	@echo "✅ Build complete: ./fileserver"

# Generate TLS certificate
cert:
	@echo "🔐 Generating self-signed TLS certificate..."
	openssl genrsa -out server.key 4096 2>/dev/null
	openssl req -new -x509 -key server.key -out server.crt -days 365 \
		-subj "/C=CN/ST=Shanghai/L=Shanghai/O=FileServer/CN=localhost" 2>/dev/null
	chmod 600 server.key
	chmod 644 server.crt
	@echo "✅ Certificate generated (valid for 365 days)"

# Run without building (requires existing binary)
run:
	@echo "🚀 Starting file server..."
	./start.sh run

# Clean build artifacts
clean:
	@echo "🧹 Cleaning up..."
	rm -f fileserver
	rm -f server.crt server.key
	rm -f *.port
	@echo "✅ Clean complete"

# Verify Go installation
check-go:
	@go version || (echo "❌ Go is not installed" && exit 1)

# Verify dependencies
check-deps:
	@echo "Checking dependencies..."
	@command -v openssl || (echo "❌ OpenSSL is not installed" && exit 1)
	@echo "✅ All dependencies found"

# Format code
fmt:
	@echo "📝 Formatting code..."
	gofmt -w main.go
	@echo "✅ Code formatted"

# Lint code (requires golangci-lint)
lint:
	@echo "🔍 Linting code..."
	@command -v golangci-lint || (echo "⚠️  golangci-lint not found, skipping" && exit 0)
	golangci-lint run
	@echo "✅ Lint complete"

# Run tests (if any)
test:
	@echo "🧪 Running tests..."
	go test -v ./...
	@echo "✅ Tests complete"

# Show help
help:
	@echo "File Server Makefile"
	@echo ""
	@echo "Usage:"
	@echo "  make build        - Build for current platform"
	@echo "  make build-linux  - Build for Linux amd64"
	@echo "  make build-release - Build optimized release"
	@echo "  make cert         - Generate TLS certificate"
	@echo "  make run          - Run server (requires built binary)"
	@echo "  make clean        - Remove build artifacts"
	@echo "  make fmt          - Format Go code"
	@echo "  make lint         - Lint Go code"
	@echo "  make test         - Run tests"
	@echo "  make check-deps   - Check dependencies"
	@echo "  make help         - Show this help"
