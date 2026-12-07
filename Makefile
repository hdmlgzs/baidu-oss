# baidu-oss 构建脚本
#
# 默认使用仓库内的 .gopath/ 作为 Go 模块与构建缓存（HERMETIC=1），
# 这样在受限环境或 CI 沙箱里也能构建，且不会污染 ~/go。
# 想用系统默认缓存：make HERMETIC=0 build

APP        := baidu-oss
HERMETIC   ?= 1
GO         ?= go

ifeq ($(HERMETIC),1)
export GOPATH      := $(CURDIR)/.gopath
export GOMODCACHE  := $(CURDIR)/.gopath/pkg/mod
export GOCACHE     := $(CURDIR)/.gopath/cache
export GOSUMDB     := off
export GOFLAGS     := -mod=mod
export GOTOOLCHAIN := local
endif

# 国内网络可加 GOPROXY=https://goproxy.cn,direct
export GOPROXY ?= https://goproxy.cn,direct

VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT   ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILDTIME?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS  := -s -w -X github.com/hdmlgzs/baidu-oss/internal/cli.Version=$(VERSION)

BIN      := bin/$(APP)
DIST     := dist

.PHONY: all build install test race vet fmt fmt-check cover clean tidy \
        linux-amd64 linux-arm64 darwin-arm64 dist docker help

all: vet test build

## build: 构建当前平台的二进制到 bin/
build:
	@mkdir -p bin
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) .
	@echo "✓ 已构建 $(BIN) ($(VERSION))"

## install: 安装到 $GOBIN（默认 ~/go/bin 或系统 PATH）
install:
	$(GO) install -trimpath -ldflags "$(LDFLAGS)" .

## test: 运行单元测试
test:
	$(GO) test ./... -count=1

## race: 带竞态检测运行测试（并发流水线必须过这一关）
race:
	$(GO) test ./... -count=1 -race

## vet: 静态检查
vet:
	$(GO) vet ./...

## cover: 生成覆盖率报告到 coverage.out
cover:
	$(GO) test ./... -count=1 -coverprofile=coverage.out -covermode=atomic
	$(GO) tool cover -func=coverage.out | tail -1
	@echo "  详细报告: $(GO) tool cover -html=coverage.out"

## fmt: 格式化代码
fmt:
	$(GO) fmt ./internal/... .

## fmt-check: 检查格式（CI 用，有未格式化文件则失败）
fmt-check:
	@out=$$(gofmt -l main.go internal/ 2>/dev/null); \
	if [ -n "$$out" ]; then echo "以下文件未格式化:"; echo "$$out"; exit 1; fi
	@echo "✓ 格式检查通过"

## tidy: 整理依赖
tidy:
	$(GO) mod tidy

## linux-amd64: 交叉编译 Linux amd64（ECS 最常用）
linux-amd64:
	@mkdir -p $(DIST)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
	  $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(DIST)/$(APP)-linux-amd64 .
	@echo "✓ $(DIST)/$(APP)-linux-amd64"

## linux-arm64: 交叉编译 Linux arm64（倚天/Graviton 实例）
linux-arm64:
	@mkdir -p $(DIST)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
	  $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(DIST)/$(APP)-linux-arm64 .
	@echo "✓ $(DIST)/$(APP)-linux-arm64"

## darwin-arm64: 交叉编译 macOS arm64（本地调试用）
darwin-arm64:
	@mkdir -p $(DIST)
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 \
	  $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(DIST)/$(APP)-darwin-arm64 .
	@echo "✓ $(DIST)/$(APP)-darwin-arm64"

## dist: 编译全部目标平台
dist: linux-amd64 linux-arm64 darwin-arm64

## docker: 构建容器镜像
docker:
	docker build -t $(APP):$(VERSION) -t $(APP):latest .

## clean: 清理构建产物（保留 .gopath 缓存以加快下次构建）
clean:
	rm -rf bin $(DIST) coverage.out

## clean-all: 连同构建缓存一起清理
clean-all: clean
	rm -rf .gopath

## help: 显示本帮助
help:
	@echo "$(APP) $(VERSION)"
	@echo
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/^## /  make /'
