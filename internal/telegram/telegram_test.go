package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ximo163/poke/internal/config"
)

func TestSend(t *testing.T) {
	var path, text, reply string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct{ Text string }
		json.NewDecoder(r.Body).Decode(&m)
		path, text = r.URL.Path, m.Text
		fmt.Fprint(w, reply)
	}))
	cfg := config.Telegram{Token: "123:SECRET", ChatID: "1", API: s.URL}
	c := New(cfg, new(net.Dialer).DialContext)

	reply = `{"ok":true}`
	if err := c.Send(context.Background(), strings.Repeat("长", 5000)); err != nil {
		t.Fatal(err)
	}
	if path != "/bot123:SECRET/sendMessage" || len([]rune(text)) > 4096 {
		t.Errorf("路径 %s，长度 %d", path, len([]rune(text)))
	}
	reply = `{"ok":false,"description":"Bad Request: chat not found"}`
	if err := c.Send(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "chat not found") {
		t.Error(err)
	}

	s.Close()
	if err := c.Send(context.Background(), "x"); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("应当失败，并且错误里不能带 token：%v", err)
	}
}

func TestHostPort(t *testing.T) {
	for api, want := range map[string]string{
		"https://api.telegram.org": "api.telegram.org:443",
		"http://127.0.0.1:8081":    "127.0.0.1:8081",
		"http://tg.example":        "tg.example:80",
	} {
		if got := HostPort(config.Telegram{API: api}); got != want {
			t.Errorf("%s 得到 %s", api, got)
		}
	}
}
