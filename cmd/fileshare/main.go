package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	defaultListenAddr    = "127.0.0.1:8765"
	defaultMaxUpload     = int64(100 << 20)
	maxDirectoryEntries  = 10_000
	maxConcurrentUploads = 1
)

type fileShareServer struct {
	root        *os.Root
	key         string
	maxUpload   int64
	uploadSlots chan struct{}
}

type fileEntry struct {
	Name     string    `json:"name"`
	Path     string    `json:"path"`
	Type     string    `json:"type"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
}

func main() {
	root := flag.String("root", "", "folder to share; on Windows, omit to choose it with the Folder Picker")
	listen := flag.String("listen", defaultListenAddr, "HTTP listen address (use 0.0.0.0:8765 for LAN/VPN access)")
	maxUpload := flag.Int64("max-upload", defaultMaxUpload, "maximum upload size in bytes")
	flag.Parse()

	if err := run(*root, *listen, *maxUpload); err != nil {
		fmt.Fprintf(os.Stderr, "[fileshare] %v\n", err)
		os.Exit(1)
	}
}

func run(rootPath, listenAddr string, maxUpload int64) error {
	if maxUpload <= 0 {
		return errors.New("max-upload must be greater than zero")
	}
	if rootPath == "" {
		var err error
		rootPath, err = chooseFolder()
		if err != nil {
			return fmt.Errorf("choose a folder: %w", err)
		}
	}
	rootPath, err := filepath.Abs(rootPath)
	if err != nil {
		return fmt.Errorf("resolve folder path: %w", err)
	}

	key, err := newAccessKey()
	if err != nil {
		return fmt.Errorf("generate access key: %w", err)
	}
	handler, err := newFileShareServer(rootPath, key, maxUpload)
	if err != nil {
		return err
	}
	defer handler.Close()

	listener, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", listenAddr, err)
	}

	fmt.Printf("Selected folder: %s\n", rootPath)
	fmt.Printf("File server listening on %s\n", listener.Addr())
	for _, url := range shareURLs(listener.Addr()) {
		fmt.Printf("Client URL: %s\n", url)
	}
	fmt.Printf("Access key (copy it now; it is not saved): %s\n", key)
	fmt.Println("Send the key in the Authorization: Bearer header.")
	if !isLoopbackListener(listener.Addr()) {
		fmt.Println("WARNING: HTTP is unencrypted. Use only on a trusted LAN/VPN; do not expose or port-forward this port to the public Internet.")
	}
	fmt.Println("Press Ctrl+C to stop the server.")

	httpServer := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    1 << 20,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serveErrors := make(chan error, 1)
	go func() {
		serveErrors <- httpServer.Serve(listener)
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			_ = httpServer.Close()
			return fmt.Errorf("shut down file server: %w", err)
		}
		return nil
	case err := <-serveErrors:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("file server stopped: %w", err)
	}
}

func newFileShareServer(rootPath, key string, maxUpload int64) (*fileShareServer, error) {
	if strings.TrimSpace(key) == "" {
		return nil, errors.New("access key cannot be empty")
	}
	if maxUpload <= 0 {
		return nil, errors.New("maximum upload size must be greater than zero")
	}
	info, err := os.Stat(rootPath)
	if err != nil {
		return nil, fmt.Errorf("open selected folder: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("selected path is not a directory: %s", rootPath)
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, fmt.Errorf("open selected folder: %w", err)
	}
	return &fileShareServer{
		root:        root,
		key:         key,
		maxUpload:   maxUpload,
		uploadSlots: make(chan struct{}, maxConcurrentUploads),
	}, nil
}

func (s *fileShareServer) Close() error {
	return s.root.Close()
}

func newAccessKey() (string, error) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", err
	}
	return "fileshare_" + hex.EncodeToString(secret[:]), nil
}

func bearerToken(r *http.Request) string {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return ""
	}
	fields := strings.Fields(values[0])
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
		return ""
	}
	return fields[1]
}

func (s *fileShareServer) authorized(r *http.Request) bool {
	return s.key != "" && hmac.Equal([]byte(s.key), []byte(bearerToken(r)))
}

func (s *fileShareServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")

	if !s.authorized(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="file-share"`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authorization required"})
		return
	}

	switch r.URL.Path {
	case "/v1/health":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case "/v1/files":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		s.listFiles(w, r)
	case "/v1/download":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		s.downloadFile(w, r)
	case "/v1/upload":
		if r.Method != http.MethodPut {
			writeMethodNotAllowed(w, http.MethodPut)
			return
		}
		s.uploadFile(w, r)
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

func (s *fileShareServer) listFiles(w http.ResponseWriter, r *http.Request) {
	rel, err := requestPath(r, true)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid relative path"})
		return
	}
	if rel != "." {
		info, err := s.root.Lstat(rel)
		if err != nil {
			writePathError(w, err)
			return
		}
		if info.Mode()&os.ModeSymlink != 0 {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
	}

	dir, err := s.root.Open(rel)
	if err != nil {
		writePathError(w, err)
		return
	}
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil {
		writePathError(w, err)
		return
	}
	if !info.IsDir() {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is not a directory"})
		return
	}

	entries, err := dir.ReadDir(maxDirectoryEntries + 1)
	if err != nil {
		writePathError(w, err)
		return
	}
	if len(entries) > maxDirectoryEntries {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "directory has too many entries; choose a narrower folder"})
		return
	}

	files := make([]fileEntry, 0, len(entries))
	for _, entry := range entries {
		entryInfo, err := entry.Info()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not read directory entry"})
			return
		}
		if entryInfo.Mode()&os.ModeSymlink != 0 {
			continue
		}
		entryType := ""
		switch {
		case entryInfo.IsDir():
			entryType = "directory"
		case entryInfo.Mode().IsRegular():
			entryType = "file"
		default:
			continue
		}
		entryPath := entry.Name()
		if rel != "." {
			entryPath = path.Join(rel, entryPath)
		}
		files = append(files, fileEntry{
			Name:     entry.Name(),
			Path:     entryPath,
			Type:     entryType,
			Size:     entryInfo.Size(),
			Modified: entryInfo.ModTime().UTC(),
		})
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].Type != files[j].Type {
			return files[i].Type == "directory"
		}
		left, right := strings.ToLower(files[i].Name), strings.ToLower(files[j].Name)
		if left != right {
			return left < right
		}
		return files[i].Name < files[j].Name
	})

	displayPath := rel
	if displayPath == "." {
		displayPath = ""
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": displayPath, "entries": files})
}

func (s *fileShareServer) downloadFile(w http.ResponseWriter, r *http.Request) {
	rel, err := requestPath(r, false)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid relative path"})
		return
	}
	info, err := s.root.Lstat(rel)
	if err != nil {
		writePathError(w, err)
		return
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	file, err := s.root.Open(rel)
	if err != nil {
		writePathError(w, err)
		return
	}
	defer file.Close()
	info, err = file.Stat()
	if err != nil {
		writePathError(w, err)
		return
	}

	name := path.Base(rel)
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": name})
	if disposition != "" {
		w.Header().Set("Content-Disposition", disposition)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, name, info.ModTime(), file)
}

func (s *fileShareServer) uploadFile(w http.ResponseWriter, r *http.Request) {
	rel, err := requestPath(r, false)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid relative path"})
		return
	}
	if r.ContentLength > s.maxUpload {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "upload exceeds the configured size limit"})
		return
	}

	select {
	case s.uploadSlots <- struct{}{}:
		defer func() { <-s.uploadSlots }()
	default:
		w.Header().Set("Retry-After", "1")
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many uploads in progress"})
		return
	}

	parent := path.Dir(rel)
	parentInfo, err := s.root.Stat(parent)
	if err != nil {
		writePathError(w, err)
		return
	}
	if !parentInfo.IsDir() {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "parent path is not a directory"})
		return
	}

	overwritten := false
	existing, err := s.root.Lstat(rel)
	switch {
	case err == nil:
		if existing.Mode()&os.ModeSymlink != 0 {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "symbolic links cannot be replaced"})
			return
		}
		if !existing.Mode().IsRegular() {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "destination is not a regular file"})
			return
		}
		overwritten = true
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		writePathError(w, err)
		return
	}

	limitedBody := http.MaxBytesReader(w, r.Body, s.maxUpload)
	body, err := io.ReadAll(limitedBody)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "upload exceeds the configured size limit"})
		} else {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "upload could not be read"})
		}
		return
	}
	file, err := s.root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		switch {
		case errors.Is(err, fs.ErrNotExist):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		case errors.Is(err, fs.ErrPermission):
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied"})
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "upload could not be saved"})
		}
		return
	}
	written, writeErr := file.Write(body)
	if writeErr == nil && written != len(body) {
		writeErr = io.ErrShortWrite
	}
	syncErr := file.Sync()
	closeErr := file.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "upload could not be saved"})
		return
	}

	status := http.StatusCreated
	if overwritten {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"ok": true, "path": rel, "size": len(body)})
}

func requestPath(r *http.Request, allowRoot bool) (string, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", err
	}
	for name := range query {
		if name != "path" {
			return "", errors.New("unexpected query parameter")
		}
	}
	values, present := query["path"]
	if !present {
		if allowRoot {
			return ".", nil
		}
		return "", errors.New("path is required")
	}
	if len(values) != 1 {
		return "", errors.New("path must be provided once")
	}
	raw := values[0]
	if raw == "" {
		if allowRoot {
			return ".", nil
		}
		return "", errors.New("path is required")
	}
	if strings.ContainsRune(raw, '\x00') || strings.Contains(raw, `\`) ||
		strings.Contains(raw, ":") || strings.HasPrefix(raw, "/") {
		return "", errors.New("invalid path")
	}
	for _, segment := range strings.Split(raw, "/") {
		if segment == ".." {
			return "", errors.New("path traversal is not allowed")
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "." {
		if allowRoot {
			return ".", nil
		}
		return "", errors.New("path is required")
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || path.IsAbs(cleaned) {
		return "", errors.New("path traversal is not allowed")
	}
	return cleaned, nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeMethodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
}

func writePathError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	case errors.Is(err, fs.ErrPermission):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied"})
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid or inaccessible path"})
	}
}

func shareURLs(addr net.Addr) []string {
	tcpAddr, ok := addr.(*net.TCPAddr)
	if !ok {
		return []string{"http://" + addr.String()}
	}
	port := strconv.Itoa(tcpAddr.Port)
	hosts := make(map[string]struct{})
	if tcpAddr.IP == nil || tcpAddr.IP.IsUnspecified() {
		hosts["127.0.0.1"] = struct{}{}
		if addrs, err := net.InterfaceAddrs(); err == nil {
			for _, addr := range addrs {
				var ip net.IP
				switch value := addr.(type) {
				case *net.IPNet:
					ip = value.IP
				case *net.IPAddr:
					ip = value.IP
				}
				if ip4 := ip.To4(); ip4 != nil && !ip4.IsLoopback() && !ip4.IsLinkLocalUnicast() {
					hosts[ip4.String()] = struct{}{}
				}
			}
		}
	} else {
		hosts[tcpAddr.IP.String()] = struct{}{}
	}
	ordered := make([]string, 0, len(hosts))
	for host := range hosts {
		ordered = append(ordered, host)
	}
	sort.Strings(ordered)
	urls := make([]string, 0, len(ordered))
	for _, host := range ordered {
		urls = append(urls, "http://"+net.JoinHostPort(host, port))
	}
	return urls
}

func isLoopbackListener(addr net.Addr) bool {
	tcpAddr, ok := addr.(*net.TCPAddr)
	return ok && tcpAddr.IP != nil && tcpAddr.IP.IsLoopback()
}
