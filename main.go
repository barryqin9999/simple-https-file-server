package main

import (
	"archive/zip"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

/*
================================================================================
  📂 File Server - HTTPS 文件共享服务
  
  功能特性:
  - 拖拽上传 / 多文件 ZIP 打包下载
  - 操作日志记录（500 条或 7 天）
  - 30 分钟无活动自动关闭（提前 5 分钟警告）
  - 核心文件/文件夹保护机制
  - 回收站（删除文件可还原）
  
  访问：https://<IP>:<PORT>
  账号：admin / admin
================================================================================
*/

// ============================================
// 📋 配置参数
// ============================================
var (
	port            = flag.Int("port", 0, "HTTPS port (0 for random)")
	dir             = flag.String("dir", "./shared", "Directory to serve files from")
	username        = flag.String("user", "admin", "Username for authentication")
	password        = flag.String("pass", "admin", "Password for authentication")
	certFile        = flag.String("tls-cert", "server.crt", "TLS certificate file")
	keyFile         = flag.String("tls-key", "server.key", "TLS key file")
	timeoutMinutes  = flag.Int("timeout-minutes", 30, "Auto-shutdown after N minutes of inactivity (0 = disabled)")
	sgID            = flag.String("sg-id", "", "Aliyun security group ID (for logging)")
	maxUploadSizeMB = flag.Int("max-upload-size", 500, "Maximum upload size in MB (default: 500)")
	lockFile        = flag.String("lock-file", "", "Path to lock.json configuration file")
	maxLogEntries   = flag.Int("max-log-entries", 500, "Maximum operation log entries to keep")
	logMaxAgeDays   = flag.Int("log-max-age-days", 7, "Maximum days to keep operation logs")
	warnBeforeTimeout = flag.Int("warn-before-timeout", 5, "Warn user N minutes before timeout (0 = disabled)")
)

// LockConfig represents the lock configuration
type LockConfig struct {
	Version       int      `json:"version"`
	LockedFolders []string `json:"lockedFolders"`
	Rules         struct {
		NoSubfolderInLocked     bool `json:"noSubfolderInLocked"`
		UploadFollowsNavigation bool `json:"uploadFollowsNavigation"`
	} `json:"rules"`
}

var lockConfig LockConfig

// OperationLogEntry represents a single operation log entry
type OperationLogEntry struct {
	Timestamp time.Time `json:"timestamp"`
	IP        string    `json:"ip"`
	Method    string    `json:"method"`
	Path      string    `json:"path"`
	Status    int       `json:"status"`
	Duration  string    `json:"duration"`
	Operation string    `json:"operation"` // browse, upload, download, delete, mkdir, rename
}

// ============================================
// 📝 操作日志模块
// ============================================

// OperationLogger manages operation logs
type OperationLogger struct {
	mu       sync.RWMutex
	entries  []OperationLogEntry
	maxCount int
	maxAge   time.Duration
}

var opLogger *OperationLogger

// newOperationLogger creates a new operation logger
func newOperationLogger(maxCount int, maxAgeDays int) *OperationLogger {
	return &OperationLogger{
		entries:  make([]OperationLogEntry, 0),
		maxCount: maxCount,
		maxAge:   time.Duration(maxAgeDays) * 24 * time.Hour,
	}
}

// cleanup removes old log entries
func (l *OperationLogger) cleanup() {
	l.mu.Lock()
	defer l.mu.Unlock()
	
	now := time.Now()
	
	// Remove entries older than maxAge
	if l.maxAge > 0 {
		cutoff := now.Add(-l.maxAge)
		for i := 0; i < len(l.entries); i++ {
			if l.entries[i].Timestamp.Before(cutoff) {
				l.entries = l.entries[i:]
				break
			}
		}
	}
	
	// Remove excess entries (keep most recent)
	if l.maxCount > 0 && len(l.entries) > l.maxCount {
		l.entries = l.entries[len(l.entries)-l.maxCount:]
	}
	
	log.Printf("📝 Log cleanup: %d entries remaining", len(l.entries))
}

// log adds a new operation log entry
func (l *OperationLogger) log(ip, method, path string, status int, duration time.Duration, operation string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	
	entry := OperationLogEntry{
		Timestamp: time.Now(),
		IP:        ip,
		Method:    method,
		Path:      path,
		Status:    status,
		Duration:  duration.String(),
		Operation: operation,
	}
	
	l.entries = append(l.entries, entry)
}

// getRecentLogs returns recent log entries
func (l *OperationLogger) getRecentLogs(limit int) []OperationLogEntry {
	l.mu.RLock()
	defer l.mu.RUnlock()
	
	if limit <= 0 || limit > len(l.entries) {
		limit = len(l.entries)
	}
	
	// Return most recent entries
	start := len(l.entries) - limit
	if start < 0 {
		start = 0
	}
	return l.entries[start:]
}

// Protected files - core system files that can be viewed/downloaded but not modified/deleted/moved
var protectedFiles = map[string]bool{
	"AGENTS.md":       true,
	"SOUL.md":         true,
	"USER.md":         true,
	"MEMORY.md":       true,
	"TOOLS.md":        true,
	"IDENTITY.md":     true,
	"BOOTSTRAP.md":    true,
	"HEARTBEAT.md":    true,
	"DREAMS.md":       true,
}

// Protected directories - system directories that can be viewed/downloaded but not modified/deleted/moved
var protectedDirs = map[string]bool{
	".git":        true,  // Git repository
	".openclaw":   true,  // OpenClaw system config
	".venv":       true,  // Python virtual environment
	".clawdhub":   true,  // ClawdHub cache
	".clawhub":    true,  // ClawHub config
	".trash":      true,  // File server trash (system managed)
	".agents":     true,  // Agents skills and config
	"memory":      true,  // Daily memory files
	"skills":      true,  // Installed skills
	"node_modules": true, // Node.js dependencies
}

var (
	maxUploadSize = 500 * 1024 * 1024 // 500MB default
)

const (
	minPort = 50000
	maxPort = 50100
	
	// Security limits
	maxDownloads = 10             // Maximum concurrent downloads
	maxZipTotalSize = 1024 * 1024 * 1024 // 1GB max total ZIP size
)

var portFilePath string

// Global state
var (
	activeDownloads int64
	activeUploads   int64
	maxUploads      int64 = 5 // max concurrent uploads
	lastActivity    int64
	shutdownOnce    sync.Once
	server          *http.Server
	shutdownConfirm int
	shutdownMu      sync.Mutex
)

// Timeout warning state
var (
	timeoutWarned   int64 // 1 = warning shown, 0 = not shown
	timeoutCancelCh = make(chan struct{}) // Channel to cancel shutdown
)

// Rate limiting
var (
	rateLimitMu       sync.Mutex
	requestCounts     = make(map[string][]time.Time) // IP -> list of request timestamps
	lastRateLimitClean int64                          // last cleanup timestamp (Unix seconds)
)

const (
	rateLimitPerSecond   = 20         // max requests per second per IP
	rateLimitWindow      = time.Second
	rateLimitCleanInterval = 60 * time.Second // cleanup interval for old IP entries

	// Trash cleanup configuration
	maxTrashAge   = 30 * 24 * time.Hour // auto-delete files older than 30 days
	maxTrashSize  = 10 * 1024 * 1024 * 1024 // 10GB max trash size
	trashCleanInterval = 1 * time.Hour  // check trash every hour
)

// FileEntry represents a file in the listing
type FileEntry struct {
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	ModTime string `json:"modTime"`
	IsDir   bool   `json:"isDir"`
}

// FileList represents a list of files
type FileList struct {
	Files []FileEntry `json:"files"`
	Path  string      `json:"path"`
}

// responseWriter wraps http.ResponseWriter to capture status code
type responseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.statusCode = code
	rw.ResponseWriter.WriteHeader(code)
}

// isProtectedFile checks if a file is in the protected files list
func isProtectedFile(filename string) bool {
	return protectedFiles[filename]
}

// isProtectedDir checks if a directory is in the protected directories list
func isProtectedDir(dirname string) bool {
	return protectedDirs[dirname]
}

// isProtected checks if a file or directory is protected
func isProtected(name string, isDir bool) bool {
	if isDir {
		return isProtectedDir(name)
	}
	return isProtectedFile(name)
}

// isInProtectedDir checks if a file is inside a protected directory (inherits protection)
func isInProtectedDir(relPath string) bool {
	// URL paths always use forward slash, split and check each component
	parts := strings.Split(relPath, "/")
	for _, part := range parts {
		if protectedDirs[part] {
			return true
		}
	}
	return false
}

// isProtectedOrInProtected checks if a file/dir is protected or inside a protected directory
func isProtectedOrInProtected(name string, isDir bool, relPath string) bool {
	// Direct protection
	if isProtected(name, isDir) {
		return true
	}
	// Inherited protection (for files inside protected dirs)
	if !isDir && isInProtectedDir(relPath) {
		return true
	}
	return false
}

// loadLockConfig loads the lock configuration from a JSON file
// Also syncs lockedFolders to protectedDirs to avoid duplicate lists
func loadLockConfig(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &lockConfig); err != nil {
		return err
	}
	// Sync LockedFolders to protectedDirs (merge data sources)
	for _, folder := range lockConfig.LockedFolders {
		protectedDirs[folder] = true
	}
	return nil
}

// isLockedFolder checks if a folder name is in the locked folders list
func isLockedFolder(name string) bool {
	for _, locked := range lockConfig.LockedFolders {
		if locked == name {
			return true
		}
	}
	return false
}

// isInLockedFolder checks if a path is inside a locked folder
func isInLockedFolder(relPath string) bool {
	if lockConfig.Rules.NoSubfolderInLocked {
		parts := strings.Split(relPath, "/")
		for _, part := range parts {
			if isLockedFolder(part) {
				return true
			}
		}
	}
	return false
}

// validatePath checks that filePath is within the served directory
// Returns the absolute path if valid, or an error
func validatePath(filePath string) (string, error) {
	absPath, err := filepath.Abs(filePath)
	if err != nil {
		return "", fmt.Errorf("invalid path")
	}
	absDir, err := filepath.Abs(*dir)
	if err != nil {
		return "", fmt.Errorf("invalid directory")
	}
	// Path must be within served directory (allow root itself)
	if absPath != absDir && !strings.HasPrefix(absPath, absDir+string(filepath.Separator)) {
		return "", fmt.Errorf("path traversal detected")
	}
	return absPath, nil
}

// getClientIP extracts client IP from request
func getClientIP(r *http.Request) string {
	// Check X-Forwarded-For header first
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		ips := strings.Split(xff, ",")
		if len(ips) > 0 {
			return strings.TrimSpace(ips[0])
		}
	}
	// Check X-Real-IP header
	if xri := r.Header.Get("X-Real-IP"); xri != "" {
		return xri
	}
	// Fall back to RemoteAddr
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	if ip == "" {
		ip = r.RemoteAddr
	}
	return ip
}

// allowRequest checks if the IP is within rate limit
func allowRequest(ip string) bool {
	rateLimitMu.Lock()
	defer rateLimitMu.Unlock()
	
	now := time.Now()
	windowStart := now.Add(-rateLimitWindow)
	
	// Periodic cleanup: remove IPs with no recent requests (every 60 seconds)
	if now.Unix()-lastRateLimitClean > 60 {
		for ipKey, timestamps := range requestCounts {
			// Remove IPs with no timestamps in the last 2 minutes
			recent := false
			for _, ts := range timestamps {
				if ts.After(now.Add(-2 * time.Minute)) {
					recent = true
					break
				}
			}
			if !recent {
				delete(requestCounts, ipKey)
			}
		}
		lastRateLimitClean = now.Unix()
	}
	
	// Get existing timestamps for this IP
	timestamps := requestCounts[ip]
	
	// Filter to keep only timestamps within the window
	validTimestamps := make([]time.Time, 0, len(timestamps))
	for _, ts := range timestamps {
		if ts.After(windowStart) {
			validTimestamps = append(validTimestamps, ts)
		}
	}
	
	// Check if limit exceeded
	if len(validTimestamps) >= rateLimitPerSecond {
		requestCounts[ip] = validTimestamps
		return false
	}
	
	// Add current request timestamp
	validTimestamps = append(validTimestamps, now)
	requestCounts[ip] = validTimestamps
	
	return true
}

// logStructured logs request in structured format
func logStructured(r *http.Request, statusCode int, start time.Time) {
	duration := time.Since(start)
	ip := getClientIP(r)
	log.Printf("[%s] %s %s %d %s %v",
		start.Format("2006-01-02 15:04:05"),
		r.Method,
		r.URL.Path,
		statusCode,
		ip,
		duration)
	
	// Log to operation logger
	operation := detectOperation(r.URL.Path, r.Method)
	if opLogger != nil {
		opLogger.log(ip, r.Method, r.URL.Path, statusCode, duration, operation)
	}
	
	// Update activity timestamp (any HTTP request is considered activity)
	updateActivity()
}

// detectOperation detects the operation type from the request
func detectOperation(path, method string) string {
	if strings.HasPrefix(path, "/api/files") && method == "POST" {
		return "upload"
	}
	if strings.HasPrefix(path, "/api/download") {
		return "download"
	}
	if strings.HasPrefix(path, "/api/delete") {
		return "delete"
	}
	if strings.HasPrefix(path, "/api/mkdir") {
		return "mkdir"
	}
	if strings.HasPrefix(path, "/api/rename") {
		return "rename"
	}
	if strings.HasPrefix(path, "/api/trash") {
		return "trash"
	}
	// Default: browse
	return "browse"
}

// ShutdownResponse represents the shutdown confirmation response
type ShutdownResponse struct {
	Confirmed int    `json:"confirmed"`
	Message   string `json:"message"`
}

func main() {
	flag.Parse()

	// Port file path: use environment TMPDIR if set, otherwise /tmp
	tmpDir := os.Getenv("TMPDIR")
	if tmpDir == "" {
		tmpDir = "/tmp"
	}
	portFilePath = filepath.Join(tmpDir, "fileserver.port")

	// Set max upload size from flag
	maxUploadSize = *maxUploadSizeMB * 1024 * 1024

	// Load password from environment variable for security
	// If not set, fall back to flag value (for backward compatibility)
	envPassword := os.Getenv("FILESERVER_PASSWORD")
	if envPassword != "" {
		*password = envPassword
	}

	// Check if running under daemon
	if os.Getenv("FILESERVER_DAEMON") != "1" {
		fmt.Fprintln(os.Stderr, "❌ Error: This program must be started by daemon.sh")
		fmt.Fprintln(os.Stderr, "   Direct execution is not allowed for safety.")
		os.Exit(1)
	}

	// Create upload directory if not exists
	if err := os.MkdirAll(*dir, 0755); err != nil {
		log.Fatalf("Failed to create directory %s: %v", *dir, err)
	}

	// Load lock configuration
	if *lockFile != "" {
		if err := loadLockConfig(*lockFile); err != nil {
			log.Printf("⚠️  Warning: Failed to load lock config: %v", err)
		} else {
			log.Printf("🔒 Lock config loaded: %d locked folders", len(lockConfig.LockedFolders))
		}
	}

	// Initialize operation logger
	opLogger = newOperationLogger(*maxLogEntries, *logMaxAgeDays)
	log.Printf("📝 Operation logger initialized (max: %d entries / %d days, cleanup on exit)",
		*maxLogEntries, *logMaxAgeDays)

	// Generate random port if not specified or 0
	selectedPort := *port
	if selectedPort == 0 {
		selectedPort = findAvailablePort()
	}

	// Write port to file with restrictive permissions
	if err := os.WriteFile(portFilePath, []byte(strconv.Itoa(selectedPort)), 0600); err != nil {
		log.Fatalf("Failed to write port file: %v", err)
	}
	log.Printf("📝 Port file written: %s (port %d)", portFilePath, selectedPort)

	// Initialize activity timestamp
	updateActivity()

	// Setup basic auth
	authHeader := basicAuthHeader(*username, *password)

	// Setup HTTP handlers with security headers and logging
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		
		// Rate limiting
		ip := getClientIP(r)
		if !allowRequest(ip) {
			logStructured(r, 429, start)
			w.Header().Set("Retry-After", "1")
			http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
			return
		}
		
		updateActivity()
		
		// Set security headers
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-XSS-Protection", "1; mode=block")
		// CSP: allow data URIs for images/fonts in CSS
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:")
		// Prevent browser caching
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		
		if !checkAuth(r, authHeader) {
			w.Header().Set("WWW-Authenticate", `Basic realm="File Server"`)
			logStructured(r, 401, start)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		
		// Wrap response writer to capture status code
		rw := &responseWriter{ResponseWriter: w, statusCode: 200}
		handleRequest(rw, r)
		logStructured(r, rw.statusCode, start)
	})

	// Create TLS config
	cert, err := tls.LoadX509KeyPair(*certFile, *keyFile)
	if err != nil {
		log.Fatalf("Failed to load TLS certificate: %v", err)
	}

	tlsConfig := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}

	server = &http.Server{
		Addr:      fmt.Sprintf(":%d", selectedPort),
		TLSConfig: tlsConfig,
	}

	// Handle graceful shutdown
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	// Start timeout monitor if enabled
	if *timeoutMinutes > 0 {
		go timeoutMonitor()
		log.Printf("⏱️  Auto-shutdown enabled: %d minutes", *timeoutMinutes)
	} else {
		log.Printf("⏱️  Auto-shutdown disabled")
	}

	if *sgID != "" {
		log.Printf("🔐 Security Group ID: %s", *sgID)
	}

	go func() {
		log.Printf("🚀 File server starting on https://0.0.0.0:%d", selectedPort)
		log.Printf("📁 Serving directory: %s", *dir)
		log.Printf("👤 Username: %s", *username)
		log.Printf("🔒 Press Ctrl+C to stop")
		
		if err := server.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server failed: %v", err)
		}
	}()

	<-sigChan
	gracefulShutdown()
}

func gracefulShutdown() {
	shutdownOnce.Do(func() {
		// Clean trash and logs before shutting down
		autoCleanTrash()
		if opLogger != nil {
			opLogger.cleanup() // Cleanup logs on exit
		}
		log.Println("\n👋 Shutting down gracefully...")
		
		// Wait for active downloads to complete (max 30 seconds)
		for i := 0; i < 30; i++ {
			if atomic.LoadInt64(&activeDownloads) == 0 {
				break
			}
			log.Printf("⏳ Waiting for active downloads to complete: %d remaining", atomic.LoadInt64(&activeDownloads))
			time.Sleep(1 * time.Second)
		}
		
		// Remove port file
		os.Remove(portFilePath)
		log.Printf("📝 Port file removed: %s", portFilePath)
		
		// Close server
		if server != nil {
			server.Close()
		}
		
		os.Exit(0)
	})
}

func timeoutMonitor() {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	
	warnThreshold := time.Duration(*timeoutMinutes-*warnBeforeTimeout) * time.Minute
	if *warnBeforeTimeout <= 0 {
		warnThreshold = time.Duration(*timeoutMinutes) * time.Minute
	}

	for range ticker.C {
		// Check if downloads are in progress
		if atomic.LoadInt64(&activeDownloads) > 0 {
			log.Printf("⏱️  Skipping timeout check: %d active downloads", atomic.LoadInt64(&activeDownloads))
			continue
		}

		lastAct := time.Unix(atomic.LoadInt64(&lastActivity), 0)
		elapsed := time.Since(lastAct)
		threshold := time.Duration(*timeoutMinutes) * time.Minute

		// Check if warning should be shown
		if *warnBeforeTimeout > 0 && elapsed > warnThreshold && atomic.LoadInt64(&timeoutWarned) == 0 {
			log.Printf("⏱️  Timeout warning: %v elapsed, warning at %v", elapsed, warnThreshold)
			atomic.StoreInt64(&timeoutWarned, 1)
			// Note: Frontend will poll for warning status
		}

		if elapsed > threshold {
			log.Printf("⏱️  Inactivity timeout: %v elapsed (threshold: %v)", elapsed, threshold)
			gracefulShutdown()
			return
		}
	}
}

func updateActivity() {
	atomic.StoreInt64(&lastActivity, time.Now().Unix())
}

func findAvailablePort() int {
	// Try random ports until we find an available one
	// Use crypto/rand for uniform distribution across port range
	b := make([]byte, 2)
	for i := 0; i < 100; i++ {
		if _, err := rand.Read(b); err != nil {
			// Fallback to time-based on crypto/rand failure
			port := minPort + (int(time.Now().UnixNano()) % (maxPort - minPort))
			ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
			if err == nil {
				ln.Close()
				return port
			}
			continue
		}
		port := minPort + ((int(b[0])<<8|int(b[1])) % (maxPort - minPort))
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err == nil {
				ln.Close()
				return port
			}
		// Refresh random bytes for next attempt
		b = make([]byte, 2)
	}
	// Fallback to any available port
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		log.Fatalf("Cannot find available port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

func basicAuthHeader(username, password string) string {
	auth := username + ":" + password
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(auth))
}

func checkAuth(r *http.Request, expectedHeader string) bool {
	auth := r.Header.Get("Authorization")
	if auth == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(auth), []byte(expectedHeader)) == 1
}

func handleRequest(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path == "" || path == "/" {
		serveIndex(w, r)
		return
	}

	// API endpoints
	if strings.HasPrefix(path, "/api/") {
		switch {
		case path == "/api/files":
			if r.Method == http.MethodGet {
				listFiles(w, r)
			} else if r.Method == http.MethodPost {
				uploadFile(w, r)
			}
		case path == "/api/download":
			downloadFiles(w, r)
		case path == "/api/delete":
			deleteFile(w, r)
		case path == "/api/delete/batch":
			deleteBatchFiles(w, r)
		case path == "/api/shutdown":
			handleShutdown(w, r)
		case path == "/api/shutdown/reset":
			resetShutdownCounter(w, r)
		case path == "/api/trash/list":
			listTrash(w, r)
		case path == "/api/trash/restore":
			restoreFromTrash(w, r)
		case path == "/api/rename":
			renameFile(w, r)
		case path == "/api/mkdir":
			createDirectory(w, r)
		case path == "/api/logs":
			getOperationLogs(w, r)
		case path == "/api/timeout/status":
			getTimeoutStatus(w, r)
		case path == "/api/timeout/reset":
			resetTimeout(w, r)
		case strings.HasPrefix(path, "/api/download/"): 
			// Check if it's a directory download request (zip=1 parameter)
			if r.URL.Query().Get("zip") == "1" {
				downloadDirAsZip(w, r)
			} else {
				downloadSingleFile(w, r)
			}
		default:
			http.Error(w, "Not found", http.StatusNotFound)
		}
		return
	}

	// Serve file download
	filePath := filepath.Join(*dir, filepath.Clean(path))
	if !strings.HasPrefix(filePath, *dir) {
		http.Error(w, "Invalid path", http.StatusBadRequest)
		return
	}

	info, err := os.Stat(filePath)
	if err != nil {
		http.Error(w, "File not found", http.StatusNotFound)
		return
	}

	if info.IsDir() {
		serveIndex(w, r)
		return
	}

	http.ServeFile(w, r, filePath)
}

func serveIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	html := strings.ReplaceAll(indexHTML, "{{SERVE_DIR}}", *dir)
	w.Write([]byte(html))
}

func listFiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Get sort parameter
	sortBy := r.URL.Query().Get("sort")
	if sortBy == "" {
		sortBy = "name" // default sort by name
	}

	files := []FileEntry{}
	// Support subdirectory navigation via ?path= parameter
	subPath := r.URL.Query().Get("path")
	listDir := *dir
	if subPath != "" {
		// Reject any path containing ".." components
		if strings.Contains(subPath, "..") {
			jsonError(w, "Invalid path", http.StatusBadRequest)
			return
		}
		// Reject absolute paths
		if strings.HasPrefix(subPath, "/") {
			jsonError(w, "Invalid path", http.StatusBadRequest)
			return
		}
		cleanPath := filepath.Clean(subPath)
		listDir = filepath.Join(*dir, cleanPath)
		// Verify the resolved path is within the served directory
		if _, err := validatePath(listDir); err != nil {
			jsonError(w, "Invalid path", http.StatusBadRequest)
			return
		}
		if _, err := os.Stat(listDir); err != nil {
			jsonError(w, "Directory not found", http.StatusNotFound)
			return
		}
	}

	entries, err := os.ReadDir(listDir)
	if err != nil {
		jsonError(w, "Failed to read directory", http.StatusInternalServerError)
		return
	}

	for _, entry := range entries {
		// Hide .trash directory from regular file listing
		if entry.Name() == ".trash" {
			continue
		}

		// Note: Core OpenClaw config files are now visible but protected from deletion/rename/move
		// Protected files: AGENTS.md, SOUL.md, USER.md, MEMORY.md, TOOLS.md, IDENTITY.md, BOOTSTRAP.md, HEARTBEAT.md

		info, err := entry.Info()
		if err != nil {
			continue
		}
		files = append(files, FileEntry{
			Name:    entry.Name(),
			Size:    info.Size(),
			ModTime: info.ModTime().Format(time.RFC3339),
			IsDir:   entry.IsDir(),
		})
	}

	// Sort: directories first, then by specified field
	switch sortBy {
	case "date":
		// Sort by modification time (newest first), directories first
		sort.Slice(files, func(i, j int) bool {
			if files[i].IsDir != files[j].IsDir {
				return files[i].IsDir // directories first
			}
			return files[i].ModTime > files[j].ModTime // newest first
		})
	case "name":
		// Sort alphabetically by name (case-insensitive), directories first
		sort.Slice(files, func(i, j int) bool {
			if files[i].IsDir != files[j].IsDir {
				return files[i].IsDir // directories first
			}
			return strings.ToLower(files[i].Name) < strings.ToLower(files[j].Name)
		})
	default:
		// Default: name sort
		sort.Slice(files, func(i, j int) bool {
			if files[i].IsDir != files[j].IsDir {
				return files[i].IsDir // directories first
			}
			return strings.ToLower(files[i].Name) < strings.ToLower(files[j].Name)
		})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(FileList{Files: files, Path: *dir})
}

func uploadFile(w http.ResponseWriter, r *http.Request) {
	// Limit concurrent uploads to prevent resource exhaustion
	if atomic.AddInt64(&activeUploads, 1) > maxUploads {
		atomic.AddInt64(&activeUploads, -1)
		jsonError(w, "Too many concurrent uploads (max 5), please retry later", http.StatusServiceUnavailable)
		return
	}
	defer atomic.AddInt64(&activeUploads, -1)

	// Limit request body size to prevent DoS
	r.Body = http.MaxBytesReader(w, r.Body, int64(maxUploadSize))
	
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		if strings.Contains(err.Error(), "http: request body too large") {
			jsonError(w, fmt.Sprintf("File too large (max %dMB)", *maxUploadSizeMB), http.StatusRequestEntityTooLarge)
			return
		}
		jsonError(w, "File too large or parse error: "+err.Error(), http.StatusBadRequest)
		return
	}

	form := r.MultipartForm
	if form == nil || form.File == nil {
		jsonError(w, "No files uploaded", http.StatusBadRequest)
		return
	}

	// Get target path from query parameter (upload follows navigation)
	targetPath := r.URL.Query().Get("path")
	if targetPath != "" {
		// Security: validate path
		if strings.Contains(targetPath, "..") || strings.HasPrefix(targetPath, "/") {
			jsonError(w, "Invalid path parameter", http.StatusBadRequest)
			return
		}
		// Check if target path is inside a locked folder
		if isInLockedFolder(targetPath) {
			jsonError(w, "Cannot upload to locked folder: "+targetPath, http.StatusForbidden)
			return
		}
	}

	uploaded := []string{}
	for _, files := range form.File {
		for _, fileHeader := range files {
			// Sanitize filename
			filename := filepath.Base(fileHeader.Filename)
			filename = strings.ReplaceAll(filename, "..", "_")
			
			// Additional sanitization: remove path separators and null bytes
			filename = strings.Map(func(r rune) rune {
				if r == '/' || r == '\\' || r == '\x00' {
					return '_'
				}
				return r
			}, filename)
			
			// Build file path based on target path (upload follows navigation)
			var filePath string
			if targetPath != "" {
				filePath = filepath.Join(*dir, targetPath, filename)
			} else {
				filePath = filepath.Join(*dir, filename)
			}
			
			// Verify the path is within the served directory (prevent path traversal)
			if _, err := validatePath(filePath); err != nil {
				jsonError(w, "Invalid file path", http.StatusBadRequest)
				return
			}
			
			// Handle duplicate filenames
			base := strings.TrimSuffix(filename, filepath.Ext(filename))
			ext := filepath.Ext(filename)
			counter := 1
			for fileExists(filePath) {
				filePath = filepath.Join(*dir, fmt.Sprintf("%s_%d%s", base, counter, ext))
				counter++
			}

			file, err := fileHeader.Open()
			if err != nil {
				jsonError(w, "Failed to open file: "+err.Error(), http.StatusInternalServerError)
				return
			}

			dst, err := os.Create(filePath)
			if err != nil {
				file.Close()
				jsonError(w, "Failed to create file: "+err.Error(), http.StatusInternalServerError)
				return
			}

			_, err = io.Copy(dst, file)
			file.Close()
			dst.Close()
			
			if err != nil {
				jsonError(w, "Failed to save file: "+err.Error(), http.StatusInternalServerError)
				return
			}

			uploaded = append(uploaded, filename)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":  true,
		"uploaded": uploaded,
		"path":     targetPath,
	})
}

func downloadFiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	
	// Check concurrent download limit
	if atomic.LoadInt64(&activeDownloads) >= maxDownloads {
		jsonError(w, fmt.Sprintf("Too many concurrent downloads (max %d)", maxDownloads), http.StatusServiceUnavailable)
		return
	}
	
	filesParam := r.URL.Query().Get("files")
	if filesParam == "" {
		jsonError(w, "No files specified", http.StatusBadRequest)
		return
	}

	files := strings.Split(filesParam, ",")
	if len(files) == 0 || (len(files) == 1 && files[0] == "") {
		jsonError(w, "No files specified", http.StatusBadRequest)
		return
	}

	// If single file, download directly using the filename from the list
	if len(files) == 1 {
		filename := strings.TrimSpace(files[0])
		if filename == "" {
			jsonError(w, "No files specified", http.StatusBadRequest)
			return
		}
		// Reuse downloadSingleFile logic but with explicit filename
		downloadSingleFileByName(w, r, filename)
		return
	}

	// Multiple files - pre-validate ALL files before sending any response

	// Collect valid files first (no HTTP headers sent yet)
	// Support both modes: "filename" (root) and "path/to/filename" (subdirectory)
	type validFile struct {
		name string
		path string
	}
	validFiles := []validFile{}
	for _, fileParam := range files {
		fileParam = strings.TrimSpace(fileParam)
		if fileParam == "" {
			continue
		}
		
		// URL decode the file parameter (frontend uses encodeURIComponent)
		decodedParam, err := url.PathUnescape(fileParam)
		if err != nil {
			log.Printf("Invalid path encoding: %s", fileParam)
			continue
		}
		
		// Security: reject path traversal
		if strings.Contains(decodedParam, "..") {
			continue
		}
		// Clean the path
		cleanPath := filepath.Clean(decodedParam)
		filePath := filepath.Join(*dir, cleanPath)
		if _, err := validatePath(filePath); err != nil {
			continue
		}
		if !fileExists(filePath) {
			continue
		}
		validFiles = append(validFiles, validFile{name: cleanPath, path: filePath})
	}

	// Now we know we have valid files, safe to send headers
	if len(validFiles) == 0 {
		jsonError(w, "No valid files found to download", http.StatusNotFound)
		return
	}

	// Check total ZIP size limit
	var totalSize int64
	for _, vf := range validFiles {
		info, err := os.Stat(vf.path)
		if err != nil {
			continue
		}
		totalSize += info.Size()
		if totalSize > maxZipTotalSize {
			jsonError(w, fmt.Sprintf("Total size exceeds limit (%.1f GB max)", float64(maxZipTotalSize)/(1024*1024*1024)), http.StatusRequestEntityTooLarge)
			return
		}
	}

	atomic.AddInt64(&activeDownloads, 1)
	defer atomic.AddInt64(&activeDownloads, -1)

	// NOW safe to send headers (all validation passed)
	zipName := fmt.Sprintf("files_%d.zip", time.Now().Unix())
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+zipName+"\"")

	zipWriter := zip.NewWriter(w)
	defer zipWriter.Close() // Ensure ZIP is closed even on error
	
	hasError := false
	for _, vf := range validFiles {
		// Check if it's a directory
		info, err := os.Stat(vf.path)
		if err != nil {
			log.Printf("ZIP: failed to stat %s: %v", vf.path, err)
			hasError = true
			continue
		}
		
		if info.IsDir() {
			// Add entire directory recursively
			if err := addDirToZip(zipWriter, vf.path, vf.name); err != nil {
				log.Printf("ZIP: failed to add directory %s: %v", vf.path, err)
				hasError = true
			}
		} else {
			// Add single file
			file, err := os.Open(vf.path)
			if err != nil {
				log.Printf("ZIP: failed to open %s: %v", vf.path, err)
				hasError = true
				continue
			}
			
			writer, err := zipWriter.Create(vf.name)
			if err != nil {
				file.Close()
				log.Printf("ZIP: failed to create entry %s: %v", vf.name, err)
				hasError = true
				continue
			}
			
			_, err = io.Copy(writer, file)
			file.Close()
			if err != nil {
				log.Printf("ZIP: failed to copy %s: %v", vf.name, err)
				hasError = true
				break
			}
		}
		
		// Flush after each item
		if err := zipWriter.Flush(); err != nil {
			log.Printf("ZIP: flush error for %s: %v", vf.name, err)
			hasError = true
			break
		}
	}

	if hasError {
		log.Printf("ZIP: errors occurred during creation")
		return
	}
	
	if err := zipWriter.Close(); err != nil {
		log.Printf("ZIP: failed to close: %v", err)
	}
}

// addDirToZip adds a directory recursively to the ZIP archive
func addDirToZip(zipWriter *zip.Writer, dirPath, zipPath string) error {
	return filepath.Walk(dirPath, func(filePath string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		
		// Skip the directory itself
		if info.IsDir() {
			return nil
		}
		
		// Get relative path within the directory
		relPath, err := filepath.Rel(dirPath, filePath)
		if err != nil {
			return err
		}
		
		// Build ZIP entry path
		zipEntryPath := filepath.Join(zipPath, relPath)
		// Convert to forward slashes for ZIP compatibility
		zipEntryPath = filepath.ToSlash(zipEntryPath)
		
		// Open file
		file, err := os.Open(filePath)
		if err != nil {
			return err
		}
		defer file.Close()
		
		// Create ZIP entry
		writer, err := zipWriter.Create(zipEntryPath)
		if err != nil {
			return err
		}
		
		// Copy file content
		_, err = io.Copy(writer, file)
		return err
	})
}

// downloadSingleFileByName downloads a single file by name (used from downloadFiles)
// Supports subdirectory paths like "subdir/file-name_test.txt"
func downloadSingleFileByName(w http.ResponseWriter, r *http.Request, filename string) {
	// Security: reject path traversal
	if strings.Contains(filename, "..") {
		http.Error(w, "Invalid filename", http.StatusBadRequest)
		return
	}
	
	// Clean but preserve the full relative path (don't use filepath.Base)
	cleanPath := filepath.Clean(filename)
	filePath := filepath.Join(*dir, cleanPath)
	
	// Security: verify path is within served directory
	if _, err := validatePath(filePath); err != nil {
		jsonError(w, "Invalid path", http.StatusBadRequest)
		return
	}
	
	if !fileExists(filePath) {
		jsonError(w, "File not found", http.StatusNotFound)
		return
	}

	// Increment active downloads counter for large file downloads
	atomic.AddInt64(&activeDownloads, 1)
	defer atomic.AddInt64(&activeDownloads, -1)

	// Use basename for download filename, but full path for file lookup
	downloadName := filepath.Base(cleanPath)
	
	// Detect content type properly
	contentType := detectContentType(filePath)
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.Header().Set("Content-Disposition", "attachment; filename=\""+downloadName+"\"")
	http.ServeFile(w, r, filePath)
}

// detectContentType detects the content type based on file extension
func detectContentType(filePath string) string {
	ext := strings.ToLower(filepath.Ext(filePath))
	switch ext {
	case ".pdf":
		return "application/pdf"
	case ".txt":
		return "text/plain"
	case ".html", ".htm":
		return "text/html"
	case ".css":
		return "text/css"
	case ".js":
		return "application/javascript"
	case ".json":
		return "application/json"
	case ".xml":
		return "application/xml"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".svg":
		return "image/svg+xml"
	case ".webp":
		return "image/webp"
	case ".mp4":
		return "video/mp4"
	case ".avi":
		return "video/x-msvideo"
	case ".mov":
		return "video/quicktime"
	case ".mp3":
		return "audio/mpeg"
	case ".wav":
		return "audio/wav"
	case ".zip":
		return "application/zip"
	case ".rar":
		return "application/vnd.rar"
	case ".tar":
		return "application/x-tar"
	case ".gz":
		return "application/gzip"
	case ".doc":
		return "application/msword"
	case ".docx":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case ".xls":
		return "application/vnd.ms-excel"
	case ".xlsx":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case ".ppt":
		return "application/vnd.ms-powerpoint"
	case ".pptx":
		return "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	case ".md":
		return "text/markdown"
	case ".go":
		return "text/plain"
	case ".py":
		return "text/plain"
	case ".java":
		return "text/plain"
	case ".c", ".cpp", ".h":
		return "text/plain"
	default:
		return "application/octet-stream" // Binary file
	}
}

// downloadDirAsZip downloads a directory as a ZIP file
func downloadDirAsZip(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	
	// Extract directory name from path
	dirName := strings.TrimPrefix(r.URL.Path, "/api/download/")
	dirName = strings.Split(dirName, "?")[0] // Remove query params
	dirName = filepath.Clean(dirName)
	
	// Security: sanitize directory name
	if dirName == "." || dirName == ".." || dirName == "" {
		jsonError(w, "Invalid directory name", http.StatusBadRequest)
		return
	}
	
	dirPath := filepath.Join(*dir, dirName)
	
	// Security: verify path is within served directory
	if _, err := validatePath(dirPath); err != nil {
		jsonError(w, "Invalid path", http.StatusBadRequest)
		return
	}
	
	// Check if directory exists
	info, err := os.Stat(dirPath)
	if err != nil || !info.IsDir() {
		jsonError(w, "Directory not found", http.StatusNotFound)
		return
	}
	
	// Check concurrent download limit
	if atomic.LoadInt64(&activeDownloads) >= maxDownloads {
		jsonError(w, fmt.Sprintf("Too many concurrent downloads (max %d)", maxDownloads), http.StatusServiceUnavailable)
		return
	}
	
	atomic.AddInt64(&activeDownloads, 1)
	defer atomic.AddInt64(&activeDownloads, -1)
	
	// Pre-calculate total directory size for limit check
	var totalDirSize int64
	err = filepath.Walk(dirPath, func(filePath string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // Continue walking even if some files fail
		}
		if !info.IsDir() {
			totalDirSize += info.Size()
			if totalDirSize > maxZipTotalSize {
				return fmt.Errorf("size limit exceeded")
			}
		}
		return nil
	})
	if err != nil || totalDirSize > maxZipTotalSize {
		jsonError(w, fmt.Sprintf("Directory size exceeds limit (%.1f GB max)", float64(maxZipTotalSize)/(1024*1024*1024)), http.StatusRequestEntityTooLarge)
		atomic.AddInt64(&activeDownloads, -1)
		return
	}
	
	// Create ZIP filename from directory name
	zipName := filepath.Base(dirName) + ".zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+zipName+"\"")
	
	zipWriter := zip.NewWriter(w)
	defer zipWriter.Close()
	
	// Walk through directory and add all files to ZIP
	err = filepath.Walk(dirPath, func(filePath string, info os.FileInfo, err error) error {
		if err != nil {
			log.Printf("ZIP dir: walk error for %s: %v", filePath, err)
			return err // Propagate error
		}
		
		// Skip the directory itself
		if info.IsDir() {
			return nil
		}
		
		// Get relative path within the directory
		relPath, err := filepath.Rel(dirPath, filePath)
		if err != nil {
			log.Printf("ZIP dir: failed to get relative path for %s: %v", filePath, err)
			return err
		}
		
		// Open file
		file, err := os.Open(filePath)
		if err != nil {
			log.Printf("ZIP dir: failed to open %s: %v", filePath, err)
			return err
		}
		defer file.Close()
		
		// Create ZIP entry with relative path
		zipEntry, err := zipWriter.Create(relPath)
		if err != nil {
			log.Printf("ZIP dir: failed to create entry %s: %v", relPath, err)
			return err
		}
		
		// Copy file content to ZIP - check error
		_, err = io.Copy(zipEntry, file)
		if err != nil {
			log.Printf("ZIP dir: error copying %s: %v", relPath, err)
			return err
		}
		
		// Flush after each file
		if err := zipWriter.Flush(); err != nil {
			log.Printf("ZIP dir: flush error for %s: %v", relPath, err)
			return err
		}
		
		return nil
	})
	
	if err != nil {
		log.Printf("ZIP dir: walk failed: %v", err)
		return
	}
}

func downloadSingleFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	
	// Extract full path from URL (supports subdirectories)
	filename := strings.TrimPrefix(r.URL.Path, "/api/download/")
	filename = strings.Split(filename, "?")[0] // Remove query params
	
	// URL decode the filename (frontend uses encodeURIComponent)
	decodedFilename, err := url.PathUnescape(filename)
	if err != nil {
		http.Error(w, "Invalid filename encoding", http.StatusBadRequest)
		return
	}
	
	// Security: reject path traversal
	if strings.Contains(decodedFilename, "..") {
		http.Error(w, "Invalid path", http.StatusBadRequest)
		return
	}
	
	// Clean but preserve the full relative path
	cleanPath := filepath.Clean(decodedFilename)
	filePath := filepath.Join(*dir, cleanPath)
	
	// Security: verify path is within served directory
	if _, err := validatePath(filePath); err != nil {
		jsonError(w, "Invalid path", http.StatusBadRequest)
		return
	}
	
	if !fileExists(filePath) {
		jsonError(w, "File not found", http.StatusNotFound)
		return
	}

	// Increment active downloads counter for large file downloads
	atomic.AddInt64(&activeDownloads, 1)
	defer atomic.AddInt64(&activeDownloads, -1)

	// Use basename for download filename
	downloadName := filepath.Base(cleanPath)
	w.Header().Set("Content-Disposition", "attachment; filename=\""+downloadName+"\"")
	http.ServeFile(w, r, filePath)
}

func deleteFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		jsonError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	fileParam := r.URL.Query().Get("file")
	if fileParam == "" {
		jsonError(w, "No file specified", http.StatusBadRequest)
		return
	}

	// Get target path from query parameter (optional, for separate path/file mode)
	targetPath := r.URL.Query().Get("path")
	
	// Build file path: support both modes
	// Mode 1: file="subfolder/filename.txt" (full path in file param)
	// Mode 2: file="filename.txt"&path="subfolder" (separate params)
	var filePath string
	var baseName string
	
	if targetPath != "" {
		// Mode 2: separate path and file
		if strings.Contains(targetPath, "..") || strings.HasPrefix(targetPath, "/") {
			jsonError(w, "Invalid path parameter", http.StatusBadRequest)
			return
		}
		baseName = filepath.Base(fileParam)
		filePath = filepath.Join(*dir, targetPath, baseName)
	} else {
		// Mode 1: full path in file parameter
		// Security: validate path
		if strings.Contains(fileParam, "..") {
			jsonError(w, "Invalid file path", http.StatusBadRequest)
			return
		}
		// Clean the path to normalize it
		cleanPath := filepath.Clean(fileParam)
		baseName = filepath.Base(cleanPath)
		filePath = filepath.Join(*dir, cleanPath)
	}
	
	// Security: validate base filename
	if baseName == "." || baseName == ".." || baseName == "" {
		jsonError(w, "Invalid filename", http.StatusBadRequest)
		return
	}

	// Check if file is protected (cannot be deleted)
	if protectedFiles[baseName] {
		jsonError(w, fmt.Sprintf("Protected file '%s' cannot be deleted", baseName), http.StatusForbidden)
		return
	}

	// Check if directory is protected (cannot be deleted)
	if isDir, _ := isDirPath(filePath); isDir && protectedDirs[baseName] {
		jsonError(w, fmt.Sprintf("Protected directory '%s' cannot be deleted", baseName), http.StatusForbidden)
		return
	}
	
	// Security: verify path is within served directory
	if _, err := validatePath(filePath); err != nil {
		jsonError(w, "Invalid path", http.StatusBadRequest)
		return
	}

	// Check if file/directory exists
	if !fileExists(filePath) {
		jsonError(w, "File not found", http.StatusNotFound)
		return
	}

	// Check if directory has too many items (prevent accidental mass deletion)
	if isDir, _ := isDirPath(filePath); isDir {
		itemCount, err := countDirItems(filePath)
		if err != nil {
			jsonError(w, "Failed to check directory contents", http.StatusInternalServerError)
			return
		}
		if itemCount > 20 {
			jsonError(w, fmt.Sprintf("Directory '%s' contains %d items (max 20). Please remove items inside first, or delete via terminal.", baseName, itemCount), http.StatusBadRequest)
			return
		}
	}

	// Move to trash instead of deleting
	if err := moveToTrash(filePath, baseName); err != nil {
		jsonError(w, "Failed to delete: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

// moveToTrash moves a file or directory to the .trash folder
func moveToTrash(filePath, filename string) error {
	trashDir := filepath.Join(*dir, ".trash")
	
	// Create .trash directory if not exists
	if err := os.MkdirAll(trashDir, 0755); err != nil {
		return fmt.Errorf("failed to create trash directory: %v", err)
	}
	
	// Generate timestamped name
	timestamp := time.Now().Format("20060102_150405")
	trashName := fmt.Sprintf("%s_%s", filename, timestamp)
	trashPath := filepath.Join(trashDir, trashName)
	
	// Move file/directory to trash
	if err := os.Rename(filePath, trashPath); err != nil {
		return fmt.Errorf("failed to move to trash: %v", err)
	}
	
	return nil
}

// TrashEntry represents a file in the trash
type TrashEntry struct {
	Name       string `json:"name"`
	OrigName   string `json:"origName"`
	Size       int64  `json:"size"`
	ModTime    string `json:"modTime"`
	IsDir      bool   `json:"isDir"`
	TrashTime  string `json:"trashTime"`
	DaysLeft   int    `json:"daysLeft,omitempty"` // days until auto-deletion
}

// getDirSize calculates total size of a directory recursively
func getDirSize(dir string) (int64, error) {
	var size int64
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			size += info.Size()
		}
		return nil
	})
	return size, err
}

// autoCleanTrash removes files older than maxTrashAge or oldest files when trash exceeds maxTrashSize
func autoCleanTrash() {
	trashDir := filepath.Join(*dir, ".trash")
	if !fileExists(trashDir) {
		return
	}

	entries, err := os.ReadDir(trashDir)
	if err != nil {
		log.Printf("Trash cleanup: failed to read trash directory: %v", err)
		return
	}

	if len(entries) == 0 {
		return
	}

	// Collect trash entries with parsed times and CORRECT sizes
	type trashItem struct {
		name      string
		size      int64
		trashTime time.Time
		path      string
	}

	var items []trashItem
	var totalSize int64

	for _, entry := range entries {
		entryPath := filepath.Join(trashDir, entry.Name())

		// Use getDirSize for directories, info.Size() for files
		var size int64
		if entry.IsDir() {
			size, _ = getDirSize(entryPath)
		} else {
			info, err := entry.Info()
			if err != nil {
				continue
			}
			size = info.Size()
		}

		_, trashTimeStr := parseTrashName(entry.Name())
		var t time.Time
		if trashTimeStr != "" {
			t, _ = time.Parse("20060102_150405", trashTimeStr)
		}
		if t.IsZero() {
			info, _ := entry.Info()
			if info != nil {
				t = info.ModTime()
			}
		}
		items = append(items, trashItem{name: entry.Name(), size: size, trashTime: t, path: entryPath})
		totalSize += size
	}

	now := time.Now()
	cleaned := 0

	// Sort by trash time (oldest first) for size-based cleanup
	sort.Slice(items, func(i, j int) bool {
		return items[i].trashTime.Before(items[j].trashTime)
	})

	// 1. Remove files older than maxTrashAge
	for i := len(items) - 1; i >= 0; i-- {
		age := now.Sub(items[i].trashTime)
		if age > maxTrashAge {
			if err := os.RemoveAll(items[i].path); err != nil {
				if !os.IsNotExist(err) {
					log.Printf("Trash cleanup: failed to delete %s: %v", items[i].name, err)
				}
				continue
			}
			log.Printf("Trash cleanup: auto-deleted %s (age: %.0f days)", items[i].name, age.Hours()/24)
			cleaned++
			totalSize -= items[i].size
		}
	}

	// 2. If still over size limit, delete oldest files first
	if totalSize > maxTrashSize {
		for _, item := range items {
			if totalSize <= maxTrashSize {
				break
			}
			// Skip if already deleted (by age cleanup or external process)
			if now.Sub(item.trashTime) > maxTrashAge {
				continue
			}
			if err := os.RemoveAll(item.path); err != nil {
				if !os.IsNotExist(err) {
					log.Printf("Trash cleanup: failed to delete %s: %v", item.name, err)
				}
				continue
			}
			log.Printf("Trash cleanup: auto-deleted %s (size limit exceeded, freed %d bytes)", item.name, item.size)
			cleaned++
			totalSize -= item.size
		}
	}

	if cleaned > 0 {
		log.Printf("Trash cleanup: removed %d items", cleaned)
	}
}

// TrashList represents a list of trashed files
type TrashList struct {
	Files []TrashEntry `json:"files"`
}

// DeleteBatchRequest represents a batch delete request
type DeleteBatchRequest struct {
	Files []string `json:"files"`
}

// RenameRequest represents a rename request
type RenameRequest struct {
	Old string `json:"old"`
	New string `json:"new"`
}

const maxBatchDelete = 10 // maximum files per batch delete

// deleteBatchFiles handles batch deletion with limit
func deleteBatchFiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req DeleteBatchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	// Check batch size limit
	if len(req.Files) > maxBatchDelete {
		jsonError(w, fmt.Sprintf("Too many items to delete (max %d)", maxBatchDelete), http.StatusBadRequest)
		return
	}

	if len(req.Files) == 0 {
		jsonError(w, "No files specified", http.StatusBadRequest)
		return
	}

	deleted := 0
	for _, fullPath := range req.Files {
		// fullPath may be a path like "skills/agent-browser" or just "file.txt"
		// Clean and validate the path
		fullPath = filepath.Clean(fullPath)
		
		// Security: validate path components
		parts := strings.Split(fullPath, string(filepath.Separator))
		for _, part := range parts {
			if part == "." || part == ".." || part == "" {
				continue
			}
		}
		
		// Check if it's a file or directory
		filePath := filepath.Join(*dir, fullPath)
		isDir := false
		if info, err := os.Stat(filePath); err == nil {
			isDir = info.IsDir()
		}
		
		// Protected file/dir check - prevent deletion of protected items
		// Also check if file is inside a protected directory (inherits protection)
		// Use the full path for inheritance check
		if isProtectedOrInProtected(filepath.Base(fullPath), isDir, fullPath) {
			log.Printf("Blocked deletion of protected item: %s", fullPath)
			continue
		}

		// Check if directory has too many items
		if isDir {
			itemCount, err := countDirItems(filePath)
			if err == nil && itemCount > 20 {
				log.Printf("Blocked deletion of large directory: %s (%d items)", fullPath, itemCount)
				continue // Skip large directories in batch delete
			}
		}

		// Security: verify path is within served directory
		if _, err := validatePath(filePath); err != nil {
			continue
		}

		// Move to trash - use base name for trash naming
		baseName := filepath.Base(fullPath)
		if err := moveToTrash(filePath, baseName); err != nil {
			log.Printf("Failed to move %s to trash: %v", fullPath, err)
			continue
		}
		deleted++
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"deleted": deleted,
	})
}

// getOperationLogs returns recent operation logs
func getOperationLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	
	// Get limit parameter
	limitStr := r.URL.Query().Get("limit")
	limit := 100 // default
	if limitStr != "" {
		if l, err := strconv.Atoi(limitStr); err == nil && l > 0 {
			limit = l
			if limit > 1000 {
				limit = 1000 // max limit
			}
		}
	}
	
	logs := opLogger.getRecentLogs(limit)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"logs": logs,
		"count": len(logs),
	})
}

// resetTimeout resets the timeout warning and extends the session
func resetTimeout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	
	// Reset warning flag
	atomic.StoreInt64(&timeoutWarned, 0)
	
	// Update activity timestamp
	updateActivity()
	
	log.Printf("⏱️  Timeout reset by user")
	
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": "Timeout reset successfully",
	})
}

// getTimeoutStatus returns current timeout status
func getTimeoutStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	
	lastAct := time.Unix(atomic.LoadInt64(&lastActivity), 0)
	elapsed := time.Since(lastAct)
	threshold := time.Duration(*timeoutMinutes) * time.Minute
	warnThreshold := time.Duration(*timeoutMinutes-*warnBeforeTimeout) * time.Minute
	
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"elapsedSeconds": int(elapsed.Seconds()),
		"timeoutSeconds": int(threshold.Seconds()),
		"warned": atomic.LoadInt64(&timeoutWarned) == 1,
		"shouldWarn": elapsed > warnThreshold && elapsed < threshold,
	})
}




// listTrash lists all files in the trash
func listTrash(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	trashDir := filepath.Join(*dir, ".trash")

	// Check if trash directory exists
	if !fileExists(trashDir) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(TrashList{Files: []TrashEntry{}})
		return
	}

	entries, err := os.ReadDir(trashDir)
	if err != nil {
		jsonError(w, "Failed to read trash directory", http.StatusInternalServerError)
		return
	}

	now := time.Now()
	files := []TrashEntry{}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			continue
		}

		// Parse original name and timestamp from trash name
		trashName := entry.Name()
		origName, trashTime := parseTrashName(trashName)

		// Calculate days left until auto-deletion
		var daysLeft int
		if trashTime != "" {
			if t, err := time.Parse("20060102_150405", trashTime); err == nil {
				age := now.Sub(t)
				remaining := maxTrashAge - age
				if remaining > 0 {
					daysLeft = int(remaining.Hours() / 24)
				}
			}
		}

		te := TrashEntry{
			Name:      trashName,
			OrigName:  origName,
			Size:      info.Size(),
			ModTime:   info.ModTime().Format(time.RFC3339),
			IsDir:     entry.IsDir(),
			TrashTime: trashTime,
		}
		if daysLeft > 0 {
			te.DaysLeft = daysLeft
		}
		files = append(files, te)
	}

	// Sort by trash time (newest first)
	sort.Slice(files, func(i, j int) bool {
		return files[i].TrashTime > files[j].TrashTime
	})

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(TrashList{Files: files})
}

// parseTrashName extracts original name and timestamp from trash name
func parseTrashName(trashName string) (origName, trashTime string) {
	// Format: <origName>_<YYYYMMDD_HHMMSS>
	// Find last underscore that precedes a timestamp pattern
	parts := strings.Split(trashName, "_")
	if len(parts) < 2 {
		return trashName, ""
	}
	
	// Check if last part looks like a timestamp (YYYYMMDD_HHMMSS or similar)
	lastPart := parts[len(parts)-1]
	if len(lastPart) == 6 || len(lastPart) == 8 { // HHMMSS or YYYYMMDD
		// Check second to last part
		if len(parts) >= 2 {
			secondLast := parts[len(parts)-2]
			if len(secondLast) == 8 || len(secondLast) == 6 {
				// This looks like a timestamp pattern
				origName = strings.Join(parts[:len(parts)-2], "_")
				trashTime = secondLast + "_" + lastPart
				return
			}
		}
	}
	
	// Fallback: split on last underscore
	lastIdx := strings.LastIndex(trashName, "_")
	if lastIdx > 0 {
		return trashName[:lastIdx], trashName[lastIdx+1:]
	}
	return trashName, ""
}

// restoreFromTrash restores a file from trash
func restoreFromTrash(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if req.Name == "" {
		jsonError(w, "No file specified", http.StatusBadRequest)
		return
	}

	trashDir := filepath.Join(*dir, ".trash")
	trashPath := filepath.Join(trashDir, req.Name)
	
	// Security: verify path is within trash directory
	absTrashPath, err := filepath.Abs(trashPath)
	if err != nil {
		jsonError(w, "Invalid path", http.StatusBadRequest)
		return
	}
	absTrashDir, err := filepath.Abs(trashDir)
	if err != nil || !strings.HasPrefix(absTrashPath, absTrashDir+string(filepath.Separator)) {
		jsonError(w, "Invalid path", http.StatusBadRequest)
		return
	}

	if !fileExists(trashPath) {
		jsonError(w, "File not found in trash", http.StatusNotFound)
		return
	}

	// Extract original name
	origName, _ := parseTrashName(req.Name)
	if origName == "" {
		origName = req.Name
	}
	
	restorePath := filepath.Join(*dir, origName)
	
	// Protected location check - prevent restoring to protected directories
	if isProtectedOrInProtected(filepath.Base(origName), false, origName) {
		jsonError(w, fmt.Sprintf("Cannot restore to protected location: %s", origName), http.StatusForbidden)
		return
	}
	
	// Handle existing file - add suffix
	if fileExists(restorePath) {
		base := strings.TrimSuffix(origName, filepath.Ext(origName))
		ext := filepath.Ext(origName)
		counter := 1
		for fileExists(restorePath) {
			restorePath = filepath.Join(*dir, fmt.Sprintf("%s_%d%s", base, counter, ext))
			counter++
		}
	}

	// Move back from trash
	if err := os.Rename(trashPath, restorePath); err != nil {
		jsonError(w, "Failed to restore: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"restored": filepath.Base(restorePath),
	})
}

// renameFile handles file/directory renaming
// createDirectory creates a new directory in the current location
func createDirectory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Name string `json:"name"`
		Path string `json:"path"` // Current path (empty = root)
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if req.Name == "" {
		jsonError(w, "Directory name is required", http.StatusBadRequest)
		return
	}

	// Security: validate directory name
	if strings.Contains(req.Name, "/") || strings.Contains(req.Name, "\\") ||
	   strings.Contains(req.Name, "..") {
		jsonError(w, "Invalid directory name", http.StatusBadRequest)
		return
	}

	if req.Name == "." || req.Name == ".." || req.Name == ".trash" {
		jsonError(w, "Invalid directory name", http.StatusBadRequest)
		return
	}

	// Build full path
	fullPath := ""
	if req.Path != "" {
		fullPath = filepath.Clean(req.Path)
	}
	
	// Check if creating in protected directory
	if isProtectedOrInProtected(req.Name, true, fullPath) {
		jsonError(w, fmt.Sprintf("Cannot create directory in protected location: %s", fullPath), http.StatusForbidden)
		return
	}
	
	// Check if creating in locked folder (rule: no subfolder in locked folders)
	if lockConfig.Rules.NoSubfolderInLocked && isInLockedFolder(fullPath) {
		jsonError(w, fmt.Sprintf("Cannot create subfolder in locked folder: %s", fullPath), http.StatusForbidden)
		return
	}

	// Build directory path
	dirPath := *dir
	if fullPath != "" {
		dirPath = filepath.Join(*dir, fullPath)
	}
	newDirPath := filepath.Join(dirPath, req.Name)

	// Security: verify path is within served directory
	if _, err := validatePath(newDirPath); err != nil {
		jsonError(w, "Invalid path", http.StatusBadRequest)
		return
	}

	// Check if directory already exists
	if fileExists(newDirPath) {
		jsonError(w, "Directory already exists", http.StatusConflict)
		return
	}

	// Create directory
	if err := os.MkdirAll(newDirPath, 0755); err != nil {
		jsonError(w, "Failed to create directory: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"name":    req.Name,
		"path":    fullPath,
	})
}

func renameFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req RenameRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if req.Old == "" || req.New == "" {
		jsonError(w, "Old and new names are required", http.StatusBadRequest)
		return
	}

	// Security: prevent path traversal - reject ".." components
	if strings.Contains(req.Old, "..") || strings.Contains(req.New, "..") {
		jsonError(w, "Invalid path: .. not allowed", http.StatusBadRequest)
		return
	}

	// Security: prevent renaming .trash
	if req.Old == ".trash" || req.New == ".trash" {
		jsonError(w, "Cannot rename .trash directory", http.StatusBadRequest)
		return
	}

	// Check if old item is a file or directory
	oldPath := filepath.Join(*dir, req.Old)
	isDir := false
	if info, err := os.Stat(oldPath); err == nil {
		isDir = info.IsDir()
	}
	
	// Protected file/dir check - prevent renaming of protected items
	// Also check if file is inside a protected directory (inherits protection)
	// Use full path for inheritance check
	oldBase := filepath.Base(req.Old)
	if isProtectedOrInProtected(oldBase, isDir, req.Old) {
		jsonError(w, fmt.Sprintf("Cannot rename protected item: %s", req.Old), http.StatusForbidden)
		return
	}

	newPath := filepath.Join(*dir, req.New)
	
	// Security: verify paths are within served directory
	if _, err := validatePath(oldPath); err != nil {
		jsonError(w, "Invalid path", http.StatusBadRequest)
		return
	}
	
	if _, err := validatePath(newPath); err != nil {
		jsonError(w, "Invalid path", http.StatusBadRequest)
		return
	}

	// Check if old file exists
	if !fileExists(oldPath) {
		jsonError(w, "File not found", http.StatusNotFound)
		return
	}

	// Check if new file already exists (allow overwrite with warning)
	allowOverwrite := r.URL.Query().Get("overwrite") == "true"
	if fileExists(newPath) && !allowOverwrite {
		jsonError(w, "A file with the new name already exists", http.StatusConflict)
		return
	}

	// Perform rename
	if err := os.Rename(oldPath, newPath); err != nil {
		jsonError(w, "Failed to rename: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"old": req.Old,
		"new": req.New,
	})
}

func handleShutdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	shutdownMu.Lock()
	shutdownConfirm++
	currentConfirm := shutdownConfirm
	shutdownMu.Unlock()

	var response ShutdownResponse
	
	if currentConfirm < 3 {
		response = ShutdownResponse{
			Confirmed: currentConfirm,
			Message:   fmt.Sprintf("确认 %d/3 - 再次点击确认关闭", currentConfirm),
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(response)
	} else {
		response = ShutdownResponse{
			Confirmed: 3,
			Message:   "正在关闭服务...",
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(response)
		
		// Trigger shutdown in background
		go func() {
			time.Sleep(500 * time.Millisecond) // Give time for response to be sent
			gracefulShutdown()
		}()
	}
}

func resetShutdownCounter(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	shutdownMu.Lock()
	shutdownConfirm = 0
	shutdownMu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "reset"})
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// isDirPath checks if a path is a directory
func isDirPath(path string) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	return info.IsDir(), nil
}

// countDirItems counts the number of direct items in a directory (non-recursive)
func countDirItems(dirPath string) (int, error) {
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return 0, err
	}
	// Exclude .trash from count
	count := 0
	for _, e := range entries {
		if e.Name() != ".trash" {
			count++
		}
	}
	return count, nil
}

func jsonError(w http.ResponseWriter, message string, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// Hide internal details from client for 5xx errors
	if status >= 500 {
		log.Printf("Internal error (hidden from client): %s", message)
		message = "Internal server error"
	}
	json.NewEncoder(w).Encode(map[string]string{"error": message})
}

const indexHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
    <meta http-equiv="Cache-Control" content="no-cache, no-store, must-revalidate">
    <meta http-equiv="Pragma" content="no-cache">
    <meta http-equiv="Expires" content="0">
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
    <title>文件服务器</title>
    <link rel="icon" type="image/png" href="data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAABAAAAAQCAYAAAAf8/9hAAAAO0lEQVR4nGNgoAWwbvr2HxumSDNRhhDSjNcQYjVjNYRUzRiGjBpABQMojkaqJCRiDcGrmZAhRGkmFQAAc0ukiEXmUlYAAAAASUVORK5CYII=" />
    <style>
        * { margin: 0; padding: 0; box-sizing: border-box; }
        body { font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif; background: #f5f5f5; padding: 20px; }
        .container { max-width: 1200px; margin: 0 auto; }
        h1 { color: #333; margin-bottom: 20px; }
        .upload-zone { border: 3px dashed #007bff; border-radius: 10px; padding: 40px; text-align: center; background: white; margin-bottom: 20px; transition: all 0.3s; }
        .upload-zone.dragover { background: #e7f3ff; border-color: #0056b3; }
        .upload-zone p { color: #666; margin-bottom: 10px; }
        .btn { background: #007bff; color: white; border: none; padding: 10px 20px; border-radius: 5px; cursor: pointer; font-size: 14px; }
        .btn:hover { background: #0056b3; }
        .btn-danger { background: #dc3545; }
        .btn-danger:hover { background: #c82333; }
        .btn-warning { background: #ffc107; color: #333; }
        .btn-warning:hover { background: #e0a800; }
        .btn-secondary { background: #6c757d; }
        .btn-secondary:hover { background: #545b62; }
        .btn:disabled { opacity: 0.5; cursor: not-allowed; }
        .file-list { background: white; border-radius: 10px; overflow: hidden; }
        .file-item { display: flex; align-items: center; padding: 15px 20px; border-bottom: 1px solid #eee; }
        .file-item:last-child { border-bottom: none; }
        .file-item:hover { background: #f8f9fa; }
        .file-icon { font-size: 24px; margin-right: 15px; }
        .file-info { flex: 1; }
        .file-name { font-weight: 500; color: #333; cursor: pointer; }
        .file-name:hover { color: #007bff; }
        .file-name.editing { background: #e7f3ff; border: 1px solid #007bff; padding: 2px 5px; border-radius: 3px; }
        .file-name input { border: none; background: transparent; font-size: inherit; font-weight: inherit; width: 100%; outline: none; }
        .file-meta { font-size: 12px; color: #999; margin-top: 4px; }
        .file-actions { display: flex; gap: 10px; }
        .checkbox { margin-right: 15px; }
        .bulk-actions { margin-bottom: 20px; padding: 15px; background: white; border-radius: 10px; display: none; }
        .bulk-actions.active { display: flex; gap: 10px; align-items: center; }
        #fileInput { display: none; }
        .progress { margin-top: 10px; }
        .progress-bar { height: 4px; background: #e9ecef; border-radius: 2px; overflow: hidden; }
        .progress-fill { height: 100%; background: #28a745; width: 0; transition: width 0.3s; }
        .toast { position: fixed; bottom: 20px; right: 20px; padding: 15px 25px; background: #333; color: white; border-radius: 5px; opacity: 0; transition: opacity 0.3s; }
        .toast.show { opacity: 1; }
        .toast.error { background: #dc3545; }
        .toast.success { background: #28a745; }
        .shutdown-btn { position: fixed; top: 20px; right: 20px; z-index: 1000; }
        .shutdown-confirm { background: #ffc107; color: #333; }
        .shutdown-confirm:hover { background: #e0a800; }
        .trash-panel { margin-top: 20px; background: white; border-radius: 10px; overflow: hidden; }
        .trash-header { display: flex; justify-content: space-between; align-items: center; padding: 15px 20px; background: #f8f9fa; border-bottom: 1px solid #eee; }
        .trash-header h3 { margin: 0; color: #666; }
        .trash-toggle { background: none; border: none; font-size: 18px; cursor: pointer; color: #666; }
        .trash-content { display: none; }
        .trash-content.show { display: block; }
        .trash-item { display: flex; align-items: center; padding: 12px 20px; border-bottom: 1px solid #eee; background: #fff5f5; }
        .trash-item:last-child { border-bottom: none; }
        .trash-info { flex: 1; }
        .trash-name { font-size: 13px; color: #666; }
        .batch-limit-warning { color: #dc3545; font-size: 12px; margin-left: 10px; }
    </style>
</head>
<body>
    <button class="btn btn-warning shutdown-btn" id="shutdownBtn" onclick="handleShutdown()">🛑 关闭服务</button>
    
    <div class="container">
        <h1>📁 文件服务器 <span id="pageVer" style="font-size:14px;color:#999;"></span> <span id="dbgStatus" style="font-size:12px;color:#f00;margin-left:10px;"></span></h1>
        <div style="padding:0 20px 8px;font-size:12px;color:#888;">📂 服务器目录：<code id="serverDirPath" style="background:#f0f0f0;padding:2px 8px;border-radius:4px;font-size:12px;">{{SERVE_DIR}}</code></div>
        
        <div class="upload-zone" id="uploadZone">
            <p>📤 拖拽文件到此处或</p>
            <button class="btn" onclick="document.getElementById('fileInput').click()">选择文件</button>
            <input type="file" id="fileInput" multiple>
            <div class="progress" id="progress" style="display:none;">
                <div class="progress-bar"><div class="progress-fill" id="progressFill"></div></div>
            </div>
        </div>

        <div class="bulk-actions" id="bulkActions">
            <span id="selectedCount">0 已选择</span>
            <button class="btn" onclick="downloadSelected()">⬇️ 下载选中</button>
            <button class="btn btn-danger" id="deleteSelectedBtn" onclick="deleteSelected()">🗑️ 删除选中</button>
            <span class="batch-limit-warning" id="batchLimitWarning" style="display:none;">(最多 10 个)</span>
            <button class="btn" onclick="clearSelection()">✖️ 清除</button>
        </div>

        <div class="file-list" style="display:flex;justify-content:space-between;align-items:center;padding:10px 20px;background:#f8f9fa;border-bottom:1px solid #eee;margin-bottom:0;">
            <span style="font-size:14px;color:#666;">文件列表</span>
            <div style="display:flex;gap:10px;align-items:center;">
                <button class="btn" onclick="showNewFolderDialog()" title="新建文件夹">📁 新建文件夹</button>
                <div>
                    <label style="font-size:13px;color:#666;">排序： </label>
                    <select id="sortSelect" onchange="loadFiles()" style="padding:4px 8px;border:1px solid #ddd;border-radius:4px;font-size:13px;">
                        <option value="name">按名称</option>
                        <option value="date">按修改时间</option>
                    </select>
                </div>
            </div>
        </div>
        <div class="breadcrumb" id="breadcrumb" style="display:none">
    <button class="btn btn-sm" onclick="goBack()" id="backBtn">⬅️ 返回</button>
    <span id="breadcrumbPath" style="margin-left:10px;color:#666;font-size:13px"></span>
</div>
<div class="file-list" id="fileList"></div>
        
        <div class="trash-panel">
            <div class="trash-header">
                <h3>🗑️ 回收站</h3>
                <div>
                    <button class="btn btn-secondary" onclick="toggleTrash()" id="trashToggleBtn">▶️ 展开</button>
                </div>
            </div>
            <div class="trash-content" id="trashContent">
                <div id="trashList" style="padding:10px 0;"></div>
            </div>
        </div>
    </div>

    <div class="toast" id="toast"></div>

    <script>
        // version: 1776175000
        let selectedFiles = new Set();
        let shutdownClickCount = 0;
        let trashExpanded = false;
        let currentPath = '';
        const MAX_BATCH_DELETE = 10;
        document.getElementById('pageVer').textContent = 'v1776175000';

        // Defer initialization to ensure DOM is fully ready
        setTimeout(function() {
            loadFiles();
            loadTrash();
            resetShutdownCounter();
        }, 0);

        // Drag and drop setup
        const uploadZone = document.getElementById('uploadZone');
        
        ['dragenter', 'dragover', 'dragleave', 'drop'].forEach(event => {
            uploadZone.addEventListener(event, e => {
                e.preventDefault();
                e.stopPropagation();
            });
        });

        ['dragenter', 'dragover'].forEach(event => {
            uploadZone.addEventListener(event, () => uploadZone.classList.add('dragover'));
        });

        ['dragleave', 'drop'].forEach(event => {
            uploadZone.addEventListener(event, () => uploadZone.classList.remove('dragover'));
        });

        uploadZone.addEventListener('drop', e => {
            const files = e.dataTransfer.files;
            uploadFiles(files);
        });

        document.getElementById('fileInput').addEventListener('change', e => {
            uploadFiles(e.target.files);
            e.target.value = '';
        });

        async function loadFiles() {
            console.log('[loadFiles] called, currentPath=' + currentPath);
            document.getElementById('dbgStatus').textContent = '⏳ loading...';
            try {
                const sortValue = document.getElementById('sortSelect').value;
                let url = '/api/files?sort=' + sortValue + '&_t=' + Date.now();
                if (currentPath) {
                    url += '&path=' + encodeURIComponent(currentPath);
                }
                console.log('[loadFiles] fetching: ' + url);
                const res = await fetch(url);
                console.log('[loadFiles] response status: ' + res.status);
                const data = await res.json();
                console.log('[loadFiles] got ' + (data.files ? data.files.length : 0) + ' files');
                document.getElementById('dbgStatus').textContent = '✅ loaded ' + (data.files ? data.files.length : 0) + ' files';
                renderFiles(data.files);
            } catch (err) {
                console.error('[loadFiles] error: ' + err.message);
                document.getElementById('dbgStatus').textContent = '❌ error: ' + err.message;
                showToast('加载文件失败: ' + err.message, true);
            }
        }

        function renderFiles(files) {
            // Update breadcrumb
            const breadcrumb = document.getElementById('breadcrumb');
            const breadcrumbPath = document.getElementById('breadcrumbPath');
            if (currentPath) {
                breadcrumb.style.display = 'block';
                breadcrumbPath.textContent = '/' + currentPath;
            } else {
                breadcrumb.style.display = 'none';
            }

            const list = document.getElementById('fileList');
            if (files.length === 0) {
                list.innerHTML = '<div class="file-item"><p style="color:#999;">暂无文件，请上传！</p></div>';
                return;
            }

            // Protected files and directories (viewable/downloadable but not deletable/renamable/movable)
            const protectedFiles = ['AGENTS.md', 'SOUL.md', 'USER.md', 'MEMORY.md', 'TOOLS.md', 'IDENTITY.md', 'BOOTSTRAP.md', 'HEARTBEAT.md', 'DREAMS.md'];
            const protectedDirs = ['.git', '.openclaw', '.venv', '.clawdhub', '.clawhub', '.trash', 'memory', 'skills', 'node_modules'];
            
            // Helper to check if current location is inside a protected directory (inherits protection)
            function isInProtectedDir(filename) {
                // Build full path: if we're in a subdirectory, include currentPath
                const fullPath = currentPath ? currentPath + '/' + filename : filename;
                // Check if any parent directory in the path is protected
                const parts = fullPath.split(/[\/\\]/);
                for (const part of parts) {
                    if (protectedDirs.includes(part)) {
                        return true;
                    }
                }
                return false;
            }
            
            list.innerHTML = files.map(f => {
                const icon = f.isDir ? '📁' : getFileIcon(f.name);
                const size = f.isDir ? '' : formatSize(f.size);
                const date = new Date(f.modTime).toLocaleDateString();
                const checked = selectedFiles.has(f.name) ? 'checked' : '';
                // Check if file/dir is directly protected OR inside a protected directory
                // For directories, also check inheritance (parent path protection)
                const isProtected = f.isDir 
                    ? protectedDirs.includes(f.name) || isInProtectedDir(f.name)
                    : protectedFiles.includes(f.name) || isInProtectedDir(f.name);
                
                if (f.isDir) {
                    // Folder: clickable to enter, can be selected and downloaded as ZIP
                    const nameStyle = isProtected ? 'color:#888;font-style:italic' : '';
                    const nameTitle = isProtected ? ' title="系统文件夹（可下载，不可修改）"' : '';
                    const deleteButton = isProtected 
                        ? '<button class="btn" style="cursor:not-allowed;opacity:0.3" title="系统文件夹，无法删除">🔒</button>'
                        : '<button class="btn btn-danger" onclick="deleteFile(\'' + escapeHtml(f.name) + '\')">\uD83D\uDDD1\uFE0F</button>';
                    // Build full path for folder download (supports subdirectories)
                    const folderPath = currentPath ? currentPath + '/' + f.name : f.name;
                    // Folder can be selected and downloaded (as ZIP), checkbox always enabled
                    return '<div class="file-item file-item-dir">' +
                        '<input type="checkbox" class="checkbox" ' + checked + ' onchange="toggleSelect(\'' + escapeHtml(f.name) + '\', this.checked)">' +
                        '<span class="file-icon">' + icon + '</span>' +
                        '<div class="file-info">' +
                        '<div class="file-name dir-name" onclick="enterDir(\'' + escapeHtml(f.name) + '\')" style="cursor:pointer;' + nameStyle + '"' + nameTitle + '>' + escapeHtml(f.name) + '</div>' +
                        '<div class="file-meta">' + date + (isProtected ? ' \u2022 🔒 系统文件夹' : '') + '</div>' +
                        '</div>' +
                        '<div class="file-actions">' +
                        '<a href="/api/download/' + encodeURIComponent(folderPath) + '?zip=1" class="btn" title="下载为 ZIP">⬇️</a>' +
                        deleteButton +
                        '</div>' +
                        '</div>';
                }
                // File
                const fileDeleteButton = isProtected 
                    ? '<button class="btn" style="cursor:not-allowed;opacity:0.3" title="核心文件，无法删除">🔒</button>'
                    : '<button class="btn btn-danger" onclick="deleteFile(\'' + escapeHtml(f.name) + '\')">\uD83D\uDDD1\uFE0F</button>';
                const fileNameStyle = isProtected ? 'color:#888;font-style:italic' : '';
                const fileNameTitle = isProtected ? ' title="核心系统文件（只读）"' : '';
                return '<div class="file-item">' +
                    '<input type="checkbox" class="checkbox" ' + checked + ' onchange="toggleSelect(\'' + escapeHtml(f.name) + '\', this.checked)"' + (isProtected ? ' disabled' : '') + '>' +
                    '<span class="file-icon">' + icon + '</span>' +
                    '<div class="file-info">' +
                    '<div class="file-name" ondblclick="startRename(\'' + escapeHtml(f.name) + '\')" style="' + fileNameStyle + '"' + fileNameTitle + '>' + escapeHtml(f.name) + '</div>' +
                    '<div class="file-meta">' + size + ' \u2022 ' + date + (isProtected ? ' \u2022 🔒 核心文件' : '') + '</div>' +
                    '</div>' +
                    '<div class="file-actions">' +
                    '<a href="/api/download/' + encodeURIComponent(currentPath ? currentPath + '/' + f.name : f.name) + '" class="btn" download>⬇️</a>' +
                    fileDeleteButton +
                    '</div>' +
                    '</div>';
            }).join('');

            updateBulkActions();
        }

        function getFileIcon(name) {
            const ext = name.split('.').pop().toLowerCase();
            const icons = {
                'pdf': '📄', 'doc': '📝', 'docx': '📝', 'txt': '📝',
                'xls': '📊', 'xlsx': '📊', 'csv': '📊',
                'jpg': '🖼️', 'jpeg': '🖼️', 'png': '🖼️', 'gif': '🖼️', 'svg': '🖼️',
                'mp4': '🎬', 'avi': '🎬', 'mov': '🎬', 'mkv': '🎬',
                'mp3': '🎵', 'wav': '🎵', 'flac': '🎵',
                'zip': '📦', 'rar': '📦', 'tar': '📦', 'gz': '📦',
                'js': '💻', 'py': '💻', 'go': '💻', 'java': '💻', 'cpp': '💻',
                'html': '🌐', 'css': '🎨', 'json': '📋', 'xml': '📋',
            };
            return icons[ext] || '📄';
        }

        function formatSize(bytes) {
            if (bytes === 0) return '0 B';
            const k = 1024;
            const sizes = ['B', 'KB', 'MB', 'GB'];
            const i = Math.floor(Math.log(bytes) / Math.log(k));
            return parseFloat((bytes / Math.pow(k, i)).toFixed(1)) + ' ' + sizes[i];
        }

        function uploadFiles(files) {
            if (files.length === 0) return;

            const formData = new FormData();
            for (const file of files) {
                formData.append('files', file);
            }

            const progress = document.getElementById('progress');
            const progressFill = document.getElementById('progressFill');
            progress.style.display = 'block';
            progressFill.style.width = '0%';

            // Upload follows navigation - include current path
            const uploadUrl = currentPath ? '/api/files?path=' + encodeURIComponent(currentPath) : '/api/files';
            const xhr = new XMLHttpRequest();
            xhr.open('POST', uploadUrl, true);
            
            xhr.upload.onprogress = e => {
                if (e.lengthComputable) {
                    const percent = (e.loaded / e.total) * 100;
                    progressFill.style.width = percent + '%';
                }
            };

            xhr.onload = () => {
                progress.style.display = 'none';
                if (xhr.status === 200) {
                    showToast('上传成功！', false);
                    loadFiles();
                } else {
                    showToast('上传失败：' + xhr.responseText, true);
                }
            };

            xhr.onerror = () => {
                progress.style.display = 'none';
                showToast('上传失败', true);
            };

            xhr.send(formData);
        }

        function toggleSelect(name, checked) {
            if (checked) {
                selectedFiles.add(name);
            } else {
                selectedFiles.delete(name);
            }
            updateBulkActions();
        }

        function updateBulkActions() {
            const bulk = document.getElementById('bulkActions');
            const count = document.getElementById('selectedCount');
            const warning = document.getElementById('batchLimitWarning');
            const deleteBtn = document.getElementById('deleteSelectedBtn');
            
            if (selectedFiles.size > 0) {
                bulk.classList.add('active');
                count.textContent = selectedFiles.size + ' 已选择';
                
                // Show warning if over batch limit
                if (selectedFiles.size > MAX_BATCH_DELETE) {
                    warning.style.display = 'inline';
                    deleteBtn.disabled = true;
                } else {
                    warning.style.display = 'none';
                    deleteBtn.disabled = false;
                }
            } else {
                bulk.classList.remove('active');
                warning.style.display = 'none';
                deleteBtn.disabled = false;
            }
        }

        function clearSelection() {
            selectedFiles.clear();
            document.querySelectorAll('.checkbox').forEach(cb => cb.checked = false);
            updateBulkActions();
        }

        async function downloadSelected() {
            if (selectedFiles.size === 0) return;
            
            // Build full paths including current directory
            const fullPaths = Array.from(selectedFiles).map(f => {
                return currentPath ? currentPath + '/' + f : f;
            });
            
            // Encode each path individually, then join with commas
            const files = fullPaths.map(f => encodeURIComponent(f)).join(',');
            window.location.href = '/api/download?files=' + files;
        }

        async function deleteFile(name) {
            if (!confirm('确定删除 "' + name + '"？')) return;

            // Build full path including current directory for protection check
            const fullPath = currentPath ? currentPath + '/' + name : name;

            try {
                const res = await fetch('/api/delete?file=' + encodeURIComponent(fullPath), { method: 'DELETE' });
                if (res.ok) {
                    showToast('文件已删除', false);
                    loadFiles();
                } else {
                    const data = await res.json();
                    showToast('删除失败：' + (data.error || '未知错误'), true);
                }
            } catch (err) {
                showToast('删除失败', true);
            }
        }

        async function deleteSelected() {
            if (selectedFiles.size === 0) return;
            
            // Check batch limit
            if (selectedFiles.size > MAX_BATCH_DELETE) {
                showToast('最多只能同时删除 ' + MAX_BATCH_DELETE + ' 个文件', true);
                return;
            }
            
            if (!confirm('确定删除 ' + selectedFiles.size + ' 个文件？')) return;

            // Build full paths including current directory
            const fullPaths = Array.from(selectedFiles).map(f => {
                return currentPath ? currentPath + '/' + f : f;
            });

            try {
                const res = await fetch('/api/delete/batch', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({ files: fullPaths })
                });
                const data = await res.json();
                if (res.ok) {
                    showToast('已删除 ' + data.deleted + ' 个文件', false);
                    selectedFiles.clear();
                    loadFiles();
                    loadTrash();
                    updateBulkActions();
                } else {
                    showToast('删除失败：' + (data.error || '未知错误'), true);
                }
            } catch (err) {
                showToast('删除失败', true);
            }
        }

        let editingFileName = null;
        
        function startRename(name) {
            // Find the file name element
            const items = document.querySelectorAll('.file-item');
            for (const item of items) {
                const nameDiv = item.querySelector('.file-name');
                if (nameDiv && nameDiv.textContent === name) {
                    // Start editing
                    editingFileName = name;
                    nameDiv.classList.add('editing');
                    const input = document.createElement('input');
                    input.type = 'text';
                    input.value = name;
                    input.style.width = '100%';
                    input.onkeydown = function(e) {
                        if (e.key === 'Enter') {
                            finishRename(name, input.value);
                        } else if (e.key === 'Escape') {
                            cancelRename(name);
                        }
                    };
                    input.onblur = function() {
                        // Use setTimeout to allow click events to fire before finishing rename
                        setTimeout(function() {
                            if (editingFileName === name) {
                                finishRename(name, input.value);
                            }
                        }, 150);
                    };
                    nameDiv.textContent = '';
                    nameDiv.appendChild(input);
                    input.focus();
                    input.select();
                    break;
                }
            }
        }
        
        function cancelRename(name) {
            editingFileName = null;
            loadFiles();
        }
        
        async function finishRename(oldName, newName) {
            if (editingFileName === null) return;
            editingFileName = null;
            
            newName = newName.trim();
            if (newName === '' || newName === oldName) {
                loadFiles();
                return;
            }
            
            // Build full paths including current directory for protection check
            const oldFullPath = currentPath ? currentPath + '/' + oldName : oldName;
            const newFullPath = currentPath ? currentPath + '/' + newName : newName;
            
            try {
                const res = await fetch('/api/rename', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({ old: oldFullPath, new: newFullPath })
                });
                const data = await res.json();
                if (res.ok) {
                    showToast('重命名成功', false);
                    loadFiles();
                } else if (res.status === 409) {
                    // File exists, ask user if they want to overwrite
                    if (confirm('文件 "' + newName + '" 已存在，是否覆盖？')) {
                        const res2 = await fetch('/api/rename?overwrite=true', {
                            method: 'POST',
                            headers: { 'Content-Type': 'application/json' },
                            body: JSON.stringify({ old: oldName, new: newName })
                        });
                        if (res2.ok) {
                            showToast('重命名成功（已覆盖）', false);
                            loadFiles();
                        } else {
                            const data2 = await res2.json();
                            showToast('重命名失败：' + (data2.error || '未知错误'), true);
                            loadFiles();
                        }
                    } else {
                        loadFiles();
                    }
                } else {
                    showToast('重命名失败：' + (data.error || '未知错误'), true);
                    loadFiles();
                }
            } catch (err) {
                showToast('重命名失败', true);
                loadFiles();
            }
        }

        async function handleShutdown() {
            try {
                const res = await fetch('/api/shutdown', { method: 'POST' });
                const data = await res.json();
                
                // 使用后端返回的确认次数
                shutdownClickCount = data.confirmed;
                
                if (data.confirmed < 3) {
                    showToast(data.message, false);
                    document.getElementById('shutdownBtn').classList.add('shutdown-confirm');
                    document.getElementById('shutdownBtn').textContent = '\u26A0\uFE0F 确认 ' + data.confirmed + '/3';
                } else {
                    showToast(data.message, false);
                    
                    setTimeout(() => {
                        showToast('服务已关闭', false);
                    }, 1000);
                }
            } catch (err) {
                showToast('关闭失败', true);
            }
        }

        function showToast(message, isError) {
            const toast = document.getElementById('toast');
            toast.textContent = message;
            toast.className = 'toast show' + (isError ? ' error' : ' success');
            setTimeout(() => toast.className = 'toast', 3000);
        }

        function escapeHtml(text) {
            const div = document.createElement('div');
            div.textContent = text;
            return div.innerHTML;
        }
        
        async function resetShutdownCounter() {
            try {
                await fetch('/api/shutdown/reset', { method: 'POST' });
            } catch (err) {
                // Ignore errors - this is just for UX improvement
            }
        }
        
        // Trash panel functions
        async function loadTrash() {
            try {
                const res = await fetch('/api/trash/list');
                const data = await res.json();
                renderTrash(data.files);
            } catch (err) {
                console.error('加载回收站失败', err);
            }
        }
        
        function renderTrash(files) {
            const list = document.getElementById('trashList');
            if (files.length === 0) {
                list.innerHTML = '<div style="padding:10px 20px;color:#999;">回收站为空</div>';
                return;
            }
            
            list.innerHTML = files.map(f => {
                const icon = f.isDir ? '📁' : getFileIcon(f.origName);
                return '<div class="trash-item">' +
                    '<span class="file-icon" style="font-size:20px;">' + icon + '</span>' +
                    '<div class="trash-info">' +
                    '<div class="trash-name">' + escapeHtml(f.origName) + ' <span style="color:#dc3545;">(已删除)</span></div>' +
                    '<div style="font-size:11px;color:#999;">删除时间: ' + f.trashTime + '</div>' +
                    '</div>' +
                    '<button class="btn" onclick="restoreTrash(\'' + escapeHtml(f.name) + '\')">♻️ 还原</button>' +
                    '</div>';
            }).join('');
        }
        
        function toggleTrash() {
            trashExpanded = !trashExpanded;
            const content = document.getElementById('trashContent');
            const btn = document.getElementById('trashToggleBtn');
            if (trashExpanded) {
                content.classList.add('show');
                btn.textContent = '🔽 收起';
                loadTrash();
            } else {
                content.classList.remove('show');
                btn.textContent = '▶️ 展开';
            }
        }
        
        async function restoreTrash(name) {
            if (!confirm('确定还原此文件？')) return;
            try {
                const res = await fetch('/api/trash/restore', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({ name: name })
                });
                const data = await res.json();
                if (res.ok) {
                    showToast('文件已还原: ' + data.restored, false);
                    loadTrash();
                    loadFiles();
                } else {
                    showToast('还原失败: ' + (data.error || '未知错误'), true);
                }
            } catch (err) {
                showToast('还原失败', true);
            }
        }
        function enterDir(name) {
            currentPath = currentPath ? currentPath + '/' + name : name;
            loadFiles();
        }

        function goBack() {
            const parts = currentPath.split('/');
            parts.pop();
            currentPath = parts.join('/');
            loadFiles();
        }

        // New folder dialog functions
        function showNewFolderDialog() {
            const folderName = prompt('请输入新文件夹名称：');
            if (!folderName || folderName.trim() === '') return;
            
            const cleanName = folderName.trim();
            
            // Validate folder name
            if (cleanName === '.' || cleanName === '..' || cleanName === '.trash') {
                showToast('无效的文件夹名称', true);
                return;
            }
            
            if (cleanName.includes('/') || cleanName.includes('\\') || cleanName.includes('..')) {
                showToast('文件夹名称包含非法字符', true);
                return;
            }
            
            createFolder(cleanName);
        }
        
        async function createFolder(name) {
            try {
                const res = await fetch('/api/mkdir', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                        name: name,
                        path: currentPath || ''
                    })
                });
                
                const data = await res.json();
                
                if (res.ok) {
                    showToast('文件夹创建成功：' + name, false);
                    loadFiles();
                } else if (res.status === 403) {
                    showToast('无法在受保护的位置创建文件夹', true);
                } else if (res.status === 409) {
                    showToast('文件夹已存在', true);
                } else {
                    showToast('创建失败：' + (data.error || '未知错误'), true);
                }
            } catch (err) {
                showToast('创建失败', true);
            }
        }
    </script>
</body>
</html>`
