package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"aisense/internal/config"
)

// Shutdown uses the existing admin authentication over loopback. Reading a
// configuration must never initialize or rewrite it in this control process.
func requestGatewayShutdown(ctx context.Context, path string) error {
	data, err := config.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read shutdown configuration: %w", err)
	}
	var cfg config.Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("decode shutdown configuration: %w", err)
	}
	admin := cfg.Server.Admin
	if !admin.Enabled || admin.Port <= 0 {
		return fmt.Errorf("the admin listener must be enabled for graceful shutdown")
	}
	base := strings.TrimRight(config.NormalizeAdminPath(admin.Path), "/")
	url := fmt.Sprintf("http://127.0.0.1:%d%s/admin/api/process/shutdown", admin.Port, base)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth(admin.Username, admin.Password)
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("contact local gateway for shutdown: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("shutdown refused with HTTP %d", resp.StatusCode)
	}
	return nil
}
