# 开发用环境变量：把 Go 的模块/构建缓存收在工作区内，
# 避免污染 ~/go，也便于在没有写权限的环境里构建。
# 用法: source .goenv.sh
export GOPATH="$PWD/.gopath"
export GOMODCACHE="$PWD/.gopath/pkg/mod"
export GOCACHE="$PWD/.gopath/cache"
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
export GOSUMDB=off
export GOFLAGS=-mod=mod
export GOTOOLCHAIN=local

# 便捷命令
gobuild() { go build -trimpath -ldflags "-s -w" -o bin/baidu-oss . "$@"; }
gotest()  { go test "$@" ./...; }
