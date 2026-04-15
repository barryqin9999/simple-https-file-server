#!/bin/bash

# start.sh - 文件服务器入口脚本
# 编译 → 启动 daemon → 守护进程管理

set -e

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DAEMON_SCRIPT="$SCRIPT_DIR/daemon.sh"

# 默认参数
TIMEOUT_MINUTES=30
INSTALL_GUARD=false

# 使用说明
usage() {
    echo "用法：$0 [选项]"
    echo ""
    echo "选项:"
    echo "  --timeout-minutes N   无交互超时分钟数（默认：30，0 = 禁用）"
    echo "  --install-guard       安装兜底保护脚本到 crontab（暂不推荐）"
    echo "  --help                显示此帮助信息"
    echo ""
    echo "示例:"
    echo "  $0                          # 默认启动（30 分钟无操作自动关闭）"
    echo "  $0 --timeout-minutes 10     # 10 分钟无操作自动关闭"
    echo "  $0 --timeout-minutes 0      # 禁用自动关闭，手动 Ctrl+C 关闭"
    echo ""
    echo "安全组配置说明："
    echo "  请在阿里云 ECS 控制台手动开放端口范围：50000-50100/TCP"
    echo "  详见 README.md 中的「安全组配置」章节"
}

# 解析参数
while [[ $# -gt 0 ]]; do
    case $1 in
        --timeout-minutes)
            TIMEOUT_MINUTES="$2"
            shift 2
            ;;
        --install-guard)
            INSTALL_GUARD=true
            shift
            ;;
        --help|-h)
            usage
            exit 0
            ;;
        *)
            echo "未知参数：$1"
            usage
            exit 1
            ;;
    esac
done

# 检查 Go 编译器（尝试多个路径）
if ! command -v go &> /dev/null; then
    # 尝试常见路径
    for p in $HOME/.local/go/bin /usr/local/go/bin /usr/lib/go/bin; do
        if [ -x "$p/go" ]; then
            export PATH="$p:$PATH"
            break
        fi
    done
fi

if ! command -v go &> /dev/null; then
    echo "❌ Go 编译器未找到"
    echo "请安装 Go：https://go.dev/doc/install"
    exit 1
fi

echo "📦 文件服务器启动中..."
echo "   超时设置：$TIMEOUT_MINUTES 分钟"
echo "   Go 版本：$(go version 2>/dev/null | awk '{print $3}')"
echo ""

# 启动守护进程（会编译、生成证书、启动服务）
exec bash "$DAEMON_SCRIPT" \
    --timeout-minutes "$TIMEOUT_MINUTES" \
    $([ "$INSTALL_GUARD" = true ] && echo "--install-guard")
