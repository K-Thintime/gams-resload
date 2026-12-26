VERSION ?= 1.0.0
BIN_DIR := bin
GO      ?= go
PYTHON  ?= python
LDFLAGS := -s -w

.PHONY: all test vet build-linux build-windows build-mac image clean

all: test build-linux image

vet:
	$(GO) vet ./...

test:
	$(GO) test ./...

# 目标运行环境：海光 C86（x86_64）+ 麒麟 V10 —— 纯静态二进制，不依赖 glibc
build-linux:
	mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/resload-linux-amd64 .

# 仅用于本机（Windows）调试 Web 控制台，不参与镜像
build-windows:
	mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/resload-windows-amd64.exe .

# 无需 Docker：用 Python 标准库直接封装镜像 tar（+ .tar.gz）
image: build-linux
	$(PYTHON) build-image.py --binary $(BIN_DIR)/resload-linux-amd64 --tag resload:$(VERSION) --gzip

clean:
	rm -rf $(BIN_DIR) dist data
