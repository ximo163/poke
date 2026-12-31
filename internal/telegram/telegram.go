// Package telegram 只发消息，不收消息：多个节点共用一个机器人，
// 同时调用 getUpdates 会互相踢掉（409 Conflict）。
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/ximo163/poke/internal/config"
)

const maxRunes = 4000 // Telegram 的上限是 4096

type Client struct {
	cfg  config.Telegram
	http *http.Client
}

type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func New(cfg config.Telegram, dial DialFunc) *Client {
	return &Client{cfg: cfg, http: &http.Client{
		Timeout:   15 * time.Second,
		Transport: &http.Transport{DialContext: dial, DisableKeepAlives: true},
	}}
}

// HostPort 返回接口所在的地址，用于自检。
func HostPort(cfg config.Telegram) string {
	u, err := url.Parse(cfg.API)
	if err != nil {
		return cfg.API
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80"}[u.Scheme]
		if port == "" {
			port = "443"
		}
	}
	return net.JoinHostPort(u.Hostname(), port)
}

func (c *Client) Send(ctx context.Context, text string) error {
	if r := []rune(text); len(r) > maxRunes {
		text = string(r[:maxRunes]) + "\n……（太长，已截断）"
	}
	return c.call(ctx, "sendMessage", map[string]any{
		"chat_id": c.cfg.ChatID, "text": text,
		"link_preview_options": map[string]bool{"is_disabled": true},
	})
}

// Check 确认 token 可用，不发消息。
func (c *Client) Check(ctx context.Context) error {
	return c.call(ctx, "getMe", map[string]any{})
}

func (c *Client) call(ctx context.Context, method string, args map[string]any) error {
	body, err := json.Marshal(args)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.cfg.API+"/bot"+c.cfg.Token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return errors.New("telegram.api 或 token 的格式不对") // 原始错误里有 token
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error // 它的文字里带着完整网址，也就带着 token
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("连不上 Telegram：%w", err)
	}
	defer resp.Body.Close()
	var out struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return fmt.Errorf("Telegram 返回 HTTP %d", resp.StatusCode)
	}
	if !out.OK {
		return fmt.Errorf("Telegram 拒绝：%s", out.Description)
	}
	return nil
}
