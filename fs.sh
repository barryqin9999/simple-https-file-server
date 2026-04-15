#!/bin/bash
# fileserver 控制脚本 - 启动/停止/状态
# 所有路径自动推导，可在任意机器使用

# 自动推导项目根目录（不写死绝对路径）
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# 临时文件目录（可被环境变量覆盖）
TMP_DIR="${TMPDIR:-/tmp}"
PORT_FILE="${TMP_DIR}/fileserver.port"

# Go 编译器路径搜索
setup_go() {
    if command -v go &> /dev/null; then
        return 0
    fi
    for p in "$HOME/.local/go/bin" "/usr/local/go/bin" "/usr/lib/go/bin" "/snap/go/current/bin"; do
        if [ -x "$p/go" ]; then
            export PATH="$p:$PATH"
            return 0
        fi
    done
    echo "❌ Go 未安装"
    echo "   安装: https://go.dev/doc/install"
    return 1
}

show_info() {
    local port=$1
    local local_ip=$(hostname -I 2>/dev/null | awk '{print $1}' || echo "127.0.0.1")
    local public_ip=""
    for api in "api.ipify.org" "ip.sb" "ifconfig.me" "icanhazip.com" "ifconfig.io"; do
        public_ip=$(curl -s --max-time 5 "https://${api}" 2>/dev/null)
        if [ -n "$public_ip" ] && [ "$public_ip" != "$local_ip" ]; then
            break
        fi
        public_ip=""
    done
    [ -z "$public_ip" ] && public_ip="$local_ip"
    echo ""
    echo "========================================="
    echo "✅ 文件服务器已就绪"
    echo "🌐 公网访问：https://${public_ip}:${port}"
    echo "🌐 内网访问：https://${local_ip}:${port}"
    echo "👤 用户名：admin"
    echo "🔑 密码：admin"
    echo "========================================="
    echo ""
}

# 服务目录：可通过环境变量 FILESERVER_SERVE_DIR 自定义，默认当前目录
SERVE_DIR="${FILESERVER_SERVE_DIR:-$(pwd)}"

setup_go
export FILESERVER_DAEMON=1

case "$1" in
    start|open|启动|打开)
        if ps aux | grep -v grep | grep -q "fileserver.*dir"; then
            PORT=$(cat "$PORT_FILE" 2>/dev/null)
            echo "✅ 文件服务已在运行"
            show_info "$PORT"
        else
            # Clean up any stale processes
            pkill -TERM fileserver 2>/dev/null
            sleep 1
            pkill -9 fileserver 2>/dev/null
            sleep 1
            cd "$SCRIPT_DIR"
            if ! go build -o fileserver main.go 2>&1; then
                echo "❌ 编译失败"
                return 1
            fi
            nohup ./fileserver -dir "$SERVE_DIR" -user admin -pass admin -timeout-minutes 0 -tls-cert server.crt -tls-key server.key -max-upload-size 500 > "${TMP_DIR}/fileserver.log" 2>&1 &
            sleep 3
            PORT=$(cat "$PORT_FILE" 2>/dev/null)
            echo "✅ 文件服务已启动"
            show_info "$PORT"
        fi
        ;;
    stop|close|关闭)
        # 先尝试温和停止（SIGTERM），给进程清理机会
        pkill -TERM fileserver 2>/dev/null
        sleep 2
        # 如果还在运行，再强制杀死
        if ps aux | grep -v grep | grep -q "fileserver.*-dir"; then
            pkill -9 fileserver 2>/dev/null
        fi
        echo "🛑 文件服务已停止"
        ;;
    status|状态)
        if ps aux | grep -v grep | grep -q "fileserver.*dir"; then
            PORT=$(cat "$PORT_FILE" 2>/dev/null)
            echo "✅ 运行中"
            show_info "$PORT"
        else
            echo "❌ 未运行"
        fi
        ;;
    *)
        echo "用法: fs.sh {start|stop|status}"
        echo "      fs.sh {启动|关闭|状态}"
        echo ""
        echo "示例:"
        echo "  bash fs.sh start    # 启动服务"
        echo "  bash fs.sh status   # 查看状态"
        echo "  bash fs.sh stop     # 停止服务"
        ;;
esac
