#!/bin/bash

# daemon.sh - 文件服务器守护进程
# 唯一负责端口管理的组件

set -e

# 自动推导项目根目录（不写死绝对路径）
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FILESERVER_DIR="${SCRIPT_DIR}"

# 临时文件目录（可被环境变量覆盖）
TMP_DIR="${TMPDIR:-/tmp}"
PORT_FILE="${TMP_DIR}/fileserver.port"
PID_FILE="${TMP_DIR}/fileserver.daemon.pid"
ACTIVITY_FILE="${TMP_DIR}/fileserver.last_activity"
DOWNLOADS_FILE="${TMP_DIR}/fileserver.active_downloads"
PORT_GUARD_SCRIPT="${FILESERVER_DIR}/port-guard.sh"

# 默认参数
TIMEOUT_MINUTES=30
INSTALL_GUARD=false
DOMAIN=""  # Let's Encrypt domain (optional)
SERVE_DIR="$HOME/.openclaw/workspace"  # served directory (default: OpenClaw workspace)

# 端口范围（与安全组预开放的范围一致）
MIN_PORT=50000
MAX_PORT=50100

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
        --domain)
            DOMAIN="$2"
            shift 2
            ;;
        --dir)
            SERVE_DIR="$2"
            shift 2
            ;;
        *)
            echo "未知参数：$1"
            exit 1
            ;;
    esac
done

# 也检查环境变量
if [ -z "$DOMAIN" ] && [ -n "$FILESERVER_DOMAIN" ]; then
    DOMAIN="$FILESERVER_DOMAIN"
fi

# 清理函数
_CLEANUP_DONE=false
cleanup() {
    if [ "$_CLEANUP_DONE" = true ]; then
        return
    fi
    _CLEANUP_DONE=true

    echo "🧹 开始清理..."

    # 停止 fileserver 子进程
    if [ -n "$FILESERVER_PID" ] && kill -0 "$FILESERVER_PID" 2>/dev/null; then
        echo "🛑 停止 fileserver (PID: $FILESERVER_PID)..."
        kill -TERM "$FILESERVER_PID" 2>/dev/null || true

        # 等待最多 10 秒
        for i in $(seq 1 10); do
            kill -0 "$FILESERVER_PID" 2>/dev/null || break
            sleep 1
        done

        # 如果还在运行，强制杀死
        if kill -0 "$FILESERVER_PID" 2>/dev/null; then
            echo "⚠️  fileserver 未响应，强制终止"
            kill -9 "$FILESERVER_PID" 2>/dev/null || true
        fi
    fi

    # 删除 PID 文件
    rm -f "$PID_FILE"

    # 删除端口文件
    rm -f "$PORT_FILE"

    # 清理 crontab（如果 port-guard.sh 已安装）
    if [ "$INSTALL_GUARD" = true ]; then
        remove_port_guard_from_crontab
    fi

    echo "✅ 清理完成"
}

# 生成自签名证书（回退方案）
generate_self_signed_certificates() {
    local cert_file="$FILESERVER_DIR/server.crt"
    local key_file="$FILESERVER_DIR/server.key"

    echo "🔐 生成自签名证书..."

    openssl req -x509 -newkey rsa:4096 \
        -keyout "$key_file" \
        -out "$cert_file" \
        -days 365 \
        -nodes \
        -subj "/C=CN/ST=Zhejiang/L=Hangzhou/O=FileServer/CN=localhost" \
        2>/dev/null

    chmod 600 "$key_file"
    chmod 644 "$cert_file"

    echo "✅ 自签名证书生成完成"
}

# 使用 certbot 申请 Let's Encrypt 证书
request_cert_with_certbot() {
    local domain="$1"
    local cert_file="$FILESERVER_DIR/server.crt"
    local key_file="$FILESERVER_DIR/server.key"
    local certbot_cert="/etc/letsencrypt/live/$domain/fullchain.pem"
    local certbot_key="/etc/letsencrypt/live/$domain/privkey.pem"

    echo "🔐 使用 certbot 申请 Let's Encrypt 证书 (域名：$domain)..."

    # 检查 certbot 是否安装
    if ! command -v certbot &> /dev/null; then
        echo "⚠️  certbot 未安装"
        return 1
    fi

    # 检查 80 端口是否被占用（standalone 模式需要）
    echo "📡 检查 80 端口..."
    if command -v ss &> /dev/null; then
        if ss -tuln 2>/dev/null | grep -q ':80 '; then
            echo "⚠️  80 端口已被占用，certbot standalone 模式无法使用"
            echo "   请先停止占用 80 端口的服务（如 nginx/apache），或使用 DNS 验证模式"
            return 1
        fi
    elif command -v netstat &> /dev/null; then
        if netstat -tuln 2>/dev/null | grep -q ':80 '; then
            echo "⚠️  80 端口已被占用，certbot standalone 模式无法使用"
            echo "   请先停止占用 80 端口的服务（如 nginx/apache），或使用 DNS 验证模式"
            return 1
        fi
    fi

    # 尝试申请证书
    if ! certbot certonly --standalone \
        -d "$domain" \
        --non-interactive \
        --agree-tos \
        --email admin@localhost \
        --http-01-port 80 \
        2>/dev/null; then
        echo "⚠️  certbot 申请失败"
        return 1
    fi

    # 复制证书到服务目录
    if [ -f "$certbot_cert" ] && [ -f "$certbot_key" ]; then
        cp "$certbot_cert" "$cert_file"
        cp "$certbot_key" "$key_file"
        chmod 600 "$key_file"
        chmod 644 "$cert_file"
        echo "✅ Let's Encrypt 证书申请成功"
        return 0
    else
        echo "⚠️  证书文件未找到"
        return 1
    fi
}

# 使用 acme.sh 申请 Let's Encrypt 证书
request_cert_with_acme() {
    local domain="$1"
    local cert_file="$FILESERVER_DIR/server.crt"
    local key_file="$FILESERVER_DIR/server.key"
    local acme_sh=""

    echo "🔐 使用 acme.sh 申请 Let's Encrypt 证书 (域名：$domain)..."

    # 检查 acme.sh 是否安装
    if command -v acme.sh &> /dev/null; then
        acme_sh="acme.sh"
    elif [ -f "$HOME/.acme.sh/acme.sh" ]; then
        acme_sh="$HOME/.acme.sh/acme.sh"
    else
        echo "⚠️  acme.sh 未安装"
        return 1
    fi

    # 尝试申请证书（standalone 模式）
    if ! $acme_sh --issue --standalone -d "$domain" 2>/dev/null; then
        echo "⚠️  acme.sh 申请失败"
        return 1
    fi

    # 安装证书到服务目录
    if ! $acme_sh --installcert -d "$domain" \
        --cert-file "$cert_file" \
        --key-file "$key_file" \
        --fullchain-file "$cert_file" \
        2>/dev/null; then
        echo "⚠️  acme.sh 安装证书失败"
        return 1
    fi

    chmod 600 "$key_file"
    chmod 644 "$cert_file"
    echo "✅ Let's Encrypt 证书申请成功 (acme.sh)"
    return 0
}

# 生成证书（优先 Let's Encrypt，回退自签名）
generate_certificates() {
    local cert_file="$FILESERVER_DIR/server.crt"
    local key_file="$FILESERVER_DIR/server.key"

    # 如果证书已存在，跳过生成
    if [ -f "$cert_file" ] && [ -f "$key_file" ]; then
        echo "✅ 证书已存在，跳过生成"
        return
    fi

    # 如果有域名，尝试申请 Let's Encrypt 证书
    if [ -n "$DOMAIN" ]; then
        echo "🌐 检测到域名：$DOMAIN"
        echo "🔐 尝试申请 Let's Encrypt 证书..."

        # 优先尝试 certbot
        if request_cert_with_certbot "$DOMAIN"; then
            echo "✅ 使用 certbot 成功申请证书"
            return
        fi

        # 尝试 acme.sh
        if request_cert_with_acme "$DOMAIN"; then
            echo "✅ 使用 acme.sh 成功申请证书"
            return
        fi

        # 都失败了，给出警告并回退到自签名
        echo ""
        echo "⚠️  ⚠️  ⚠️  警告 ⚠️  ⚠️  ⚠️"
        echo "Let's Encrypt 证书申请失败（域名：$DOMAIN）"
        echo "可能原因："
        echo "  - 80 端口被占用（standalone 模式需要）"
        echo "  - 域名未解析到本服务器"
        echo "  - certbot/acme.sh 未安装或配置错误"
        echo ""
        echo "将回退到自签名证书（浏览器会显示安全警告）"
        echo ""
    fi

    # 回退到自签名证书
    generate_self_signed_certificates
}

# 编译 fileserver
compile_fileserver() {
    echo "🔨 编译 fileserver..."

    cd "$FILESERVER_DIR"

    # 如果 go 不在 PATH 中，尝试常见安装路径
    if ! command -v go &> /dev/null; then
        for p in "$HOME/.local/go/bin" "/usr/local/go/bin" "/usr/lib/go/bin" "/snap/go/current/bin"; do
            if [ -x "$p/go" ]; then
                export PATH="$p:$PATH"
                echo "   Go 已添加到 PATH: $p"
                break
            fi
        done
    fi

    if ! command -v go &> /dev/null; then
        echo "❌ Go 未安装，无法编译"
        echo "   安装 Go: https://go.dev/doc/install"
        exit 1
    fi

    local output
    output=$(go build -o fileserver main.go 2>&1)
    if [ $? -eq 0 ]; then
        echo "✅ 编译完成"
    else
        echo "❌ 编译失败:"
        echo "$output"
        exit 1
    fi
}

# 从 crontab 移除 port-guard
remove_port_guard_from_crontab() {
    echo "🗑️  从 crontab 移除 port-guard..."

    if ! command -v crontab &> /dev/null; then
        return
    fi

    local lockfile="/tmp/fileserver.crontab.lock"
    (
        flock -x 200 2>/dev/null || true
        local current_crontab
        current_crontab=$(crontab -l 2>/dev/null || echo "")
        local new_crontab
        new_crontab=$(echo "$current_crontab" | grep -v "port-guard\.sh" || echo "")
        if [ -n "$new_crontab" ]; then
            echo "$new_crontab" | crontab -
        else
            crontab -r 2>/dev/null || true
        fi
    ) 200>"$lockfile"

    rm -f "$lockfile"
    echo "✅ port-guard 已从 crontab 移除"
}

# 安装 port-guard 到 crontab
install_port_guard_to_crontab() {
    echo "📅 安装 port-guard 到 crontab..."

    if ! command -v crontab &> /dev/null; then
        echo "⚠️  crontab 不可用，跳过安装"
        return
    fi

    local lockfile="/tmp/fileserver.crontab.lock"
    (
        flock -x 200 2>/dev/null || true
        local current_crontab
        current_crontab=$(crontab -l 2>/dev/null || echo "")

        if echo "$current_crontab" | grep -q "port-guard.sh"; then
            echo "✅ port-guard 已在 crontab 中"
            return
        fi

        local new_entry="* * * * * $PORT_GUARD_SCRIPT 2>/dev/null"

        if [ -n "$current_crontab" ]; then
            echo -e "$current_crontab\n$new_entry" | crontab -
        else
            echo "$new_entry" | crontab -
        fi
    ) 200>"$lockfile"

    rm -f "$lockfile"
    echo "✅ port-guard 已安装到 crontab"
}

# 启动前检查
pre_start_check() {
    echo "🔍 启动前检查..."

    # 检查残留的端口文件
    if [ -f "$PORT_FILE" ]; then
        local old_port=$(cat "$PORT_FILE" 2>/dev/null || echo "")
        echo "⚠️  发现残留端口文件：$PORT_FILE (端口：$old_port)"

        # 检查旧进程是否还在运行
        local old_pid=""
        if [ -f "$PID_FILE" ]; then
            old_pid=$(cat "$PID_FILE" 2>/dev/null || echo "")
        fi

        if [ -n "$old_pid" ] && kill -0 "$old_pid" 2>/dev/null; then
            echo "⚠️  旧进程仍在运行 (PID: $old_pid)，先停止它"
            kill "$old_pid" 2>/dev/null || true
            sleep 2
            if kill -0 "$old_pid" 2>/dev/null; then
                kill -9 "$old_pid" 2>/dev/null || true
            fi
        fi

        rm -f "$PORT_FILE"
        rm -f "$PID_FILE"
        echo "✅ 残留文件已清理"
    fi

    # 检查 crontab 是否有 port-guard.sh
    if command -v crontab &> /dev/null; then
        if crontab -l 2>/dev/null | grep -q "port-guard.sh"; then
            echo "ℹ️  crontab 中已存在 port-guard.sh"
        fi
    fi
}

# 信号处理
handle_signal() {
    echo ""
    echo "📶 收到终止信号，开始关闭..."
    cleanup
    exit 0
}

# 主程序
main() {
    echo "🚀 文件服务器守护进程启动"
    echo "📝 超时设置：$TIMEOUT_MINUTES 分钟"
    echo "🔌 端口范围：$MIN_PORT-$MAX_PORT"
    if [ "$INSTALL_GUARD" = true ]; then
        echo "🛡️  兜底保护：已启用"
    fi

    # 设置信号处理
    trap handle_signal SIGINT SIGTERM EXIT

    # 写入 PID 文件
    echo $$ > "$PID_FILE"

    # 启动前检查
    pre_start_check

    # 编译 fileserver
    compile_fileserver

    # 生成证书
    generate_certificates

    # 服务目录：默认 ~/.openclaw/workspace，可被 --dir 参数或 FILESERVER_SERVE_DIR 环境变量覆盖
    if [ -z "$SERVE_DIR" ]; then
        SERVE_DIR="${FILESERVER_SERVE_DIR:-$HOME/.openclaw/workspace}"
    fi

    # 启动 fileserver
    echo "🚀 启动 fileserver..."
    echo "📁 服务目录：$SERVE_DIR"
    if [ -n "$DOMAIN" ]; then
        echo "🌐 域名：$DOMAIN"
    fi

    cd "$FILESERVER_DIR"

    FILESERVER_ARGS="-dir $SERVE_DIR -user admin -pass admin -timeout-minutes $TIMEOUT_MINUTES"
    FILESERVER_ARGS="$FILESERVER_ARGS -tls-cert server.crt -tls-key server.key"
    FILESERVER_ARGS="$FILESERVER_ARGS -max-upload-size 500"

    # 启动子进程，注入环境变量
    FILESERVER_DAEMON=1 ./fileserver $FILESERVER_ARGS &
    FILESERVER_PID=$!

    echo "✅ fileserver 已启动 (PID: $FILESERVER_PID)"

    # 等待端口文件生成
    sleep 2

    if [ ! -f "$PORT_FILE" ]; then
        echo "❌ 端口文件未生成，fileserver 可能启动失败"
        cleanup
        exit 1
    fi

    local port=$(cat "$PORT_FILE")
    # 获取公网 IP（多 API 回退，避免单点失败）
    local local_ip=$(hostname -I 2>/dev/null | awk '{print $1}' || echo "127.0.0.1")
    local public_ip=""
    
    # 尝试多个 API 获取公网 IP
    for api in "api.ipify.org" "ip.sb" "ifconfig.me" "icanhazip.com" "ifconfig.io"; do
        public_ip=$(curl -s --max-time 5 "https://${api}" 2>/dev/null)
        if [ -n "$public_ip" ] && [ "$public_ip" != "$local_ip" ]; then
            break
        fi
        public_ip=""
    done
    
    # 如果所有 API 都失败，使用内网 IP 作为备选
    if [ -z "$public_ip" ]; then
        public_ip="$local_ip"
    fi

    echo ""
    echo "========================================="
    echo "✅ 文件服务器已就绪"
    if [ -n "$DOMAIN" ]; then
        echo "🌐 域名访问：https://${DOMAIN}:${port}"
    fi
    echo "🌐 公网访问：https://${public_ip:-${local_ip}}:${port}"
    if [ -n "$public_ip" ] && [ "$public_ip" != "$local_ip" ]; then
        echo "🌐 内网访问：https://${local_ip}:${port}"
    fi
    echo "👤 用户名：admin"
    echo "🔑 密码：admin"
    echo "========================================="
    echo ""
    echo "按 Ctrl+C 关闭服务"

    # 心跳监控循环（每 10 秒）
    while true; do
        # 检查 fileserver PID 是否存活
        if ! kill -0 "$FILESERVER_PID" 2>/dev/null; then
            echo "❌ fileserver 进程已退出"
            cleanup
            exit 1
        fi

        sleep 10
    done
}

# 运行主程序
main
