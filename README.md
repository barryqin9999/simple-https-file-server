# Simple HTTPS File Server

轻量级 Go HTTPS 文件共享服务，单文件实现，Web UI 拖拽上传，多文件 ZIP 打包下载。

**一句话描述**：快速搭建一个安全的 HTTPS 文件上传下载服务器。

---

## 系统依赖

### 必需依赖

| 依赖 | 版本 | 用途 |
|------|------|------|
| **Go** | 1.22+ | 编译运行 |
| **Bash** | 4.0+ | 启动脚本执行 |

### 可选依赖

| 依赖 | 用途 |
|------|------|
| **OpenSSL** | 生成 TLS 证书（`make cert`） |
| **certbot / acme.sh** | Let's Encrypt 正式证书 |

### 安装依赖

#### Ubuntu / Debian

```bash
# Go 1.22+ (官方安装)
curl -OL https://go.dev/dl/go1.22.5.linux-amd64.tar.gz
sudo tar -C /usr/local -xzf go1.22.5.linux-amd64.tar.gz
export PATH=$PATH:/usr/local/go/bin

# 或使用 snap
sudo snap install go --classic

# OpenSSL（通常已安装）
sudo apt install openssl
```

#### CentOS / RHEL / Alibaba Cloud Linux

```bash
# Go（手动安装）
curl -OL https://go.dev/dl/go1.22.5.linux-amd64.tar.gz
sudo tar -C /usr/local -xzf go1.22.5.linux-amd64.tar.gz
export PATH=$PATH:/usr/local/go/bin

# 或 yum（版本可能较旧）
sudo yum install go

# OpenSSL
sudo yum install openssl
```

#### macOS

```bash
# Homebrew
brew install go
brew install openssl
```

### 验证安装

```bash
# 检查 Go
go version
# 输出: go version go1.22.x linux/amd64

# 检查 OpenSSL
openssl version
# 输出: OpenSSL 1.1.1k ...

# 检查 Bash
bash --version
# 输出: GNU bash, version 4.x.x
```

### 无外部 Go 模块依赖

本项目使用 **Go 标准库**，无第三方模块依赖：

```
标准库模块：
archive/zip, crypto/rand, crypto/tls, encoding/json,
flag, fmt, io, log, net, net/http, os, path/filepath,
sort, strconv, strings, sync, syscall, time
```

编译时无需 `go mod download`，直接构建即可。

---

## 快速启动

```bash
cd simple-https-file-server
bash start.sh                    # 默认启动
bash start.sh --timeout-minutes 30  # 30 分钟无操作自动关闭
```

启动后访问：
- 地址：`https://<你的 IP>:<端口>`
- 用户名：`admin`
- 密码：`admin`

---

## 如何使用

### 1. 启动服务

```bash
bash start.sh --timeout-minutes 30
```

### 2. 打开浏览器

复制地址到浏览器，首次访问提示证书不安全 → 点「继续访问」

### 3. 上传文件

- 拖拽文件到上传区域
- 或点击「选择文件」按钮
- 支持多文件，单文件最大 500MB

### 4. 下载文件

- 单文件：点击文件名
- 多文件：勾选后点「⬇️ 下载选中」（自动打包 ZIP）
- 文件夹：点击文件夹旁的 ⬇️ 按钮

### 5. 其他操作

- 重命名：双击文件名
- 删除：点击 🗑️ 按钮（移入回收站）
- 还原：展开回收站 → 点击「♻️ 还原」

---

## 工作原理

### 架构

```
浏览器 ──HTTPS──→ Go HTTP Server
                    │
                    ├── Web UI（嵌入 HTML/CSS/JS）
                    ├── 文件操作 API
                    ├── Basic Auth 认证
                    └── TLS 自签名证书
```

### 核心文件

| 文件 | 职责 |
|------|------|
| `main.go` | 单文件 Go 服务器（Web UI + API） |
| `daemon.sh` | 守护进程（编译/启动/监控） |
| `fs.sh` | 快捷控制脚本 |
| `start.sh` | 入口脚本 |

### 关键机制

**路径安全**：统一 `validatePath()` 函数防止路径遍历  
**并发保护**：atomic 计数器限制上传/下载并发  
**超时关闭**：后台监控线程定期检查活动时间  
**ZIP 保护**：大小限制防止 ZIP 炸弹

---

## 功能列表

| 功能 | 说明 |
|------|------|
| HTTPS | 自签名证书 |
| 上传 | 拖拽/点击，多文件，500MB |
| 下载 | 单文件/批量 ZIP/文件夹 ZIP |
| 浏览 | 文件夹导航，排序 |
| 重命名 | 双击文件名 |
| 删除 | 回收站机制 |
| 新建文件夹 | 网页端创建 |

---

## 文件保护

可配置受保护的文件/文件夹（不可删除/重命名）：
- 硬编码保护列表
- 保护继承（子内容自动继承）

---

## 参数

| 参数 | 说明 | 默认值 |
|------|------|--------|
| `--timeout-minutes N` | 超时关闭（分钟） | 0（不关闭） |
| `--domain <域名>` | Let's Encrypt 域名 | — |
| `--dir <目录>` | 服务目录 | 当前目录 |

---

## 构建

```bash
make build          # 常规构建
make build-release  # 优化构建
make cert           # 生成证书
make clean          # 清理
```

---

## 开发历程

见 [HISTORY.md](HISTORY.md) 和 [TROUBLESHOOTING.md](TROUBLESHOOTING.md)。