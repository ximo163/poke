package wire

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func serve(t *testing.T, h http.Handler) int {
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s.Listener.Addr().(*net.TCPAddr).Port
}

func failureOf(t *testing.T, err error) Failure {
	t.Helper()
	var ask *AskError
	if !errors.As(err, &ask) {
		t.Fatalf("应当失败，得到 %v", err)
	}
	return ask.Failure
}

func TestAsk(t *testing.T) {
	s := NewSealer("same secret")
	var got []*Report
	port := serve(t, Handler(s, func(r *Report) { got = append(got, r) }, func() *Report { return &Report{From: "b"} }))
	c := NewClient(s, port)

	r, via, err := c.Ask(context.Background(), []string{"127.0.0.1"}, &Report{From: "a"})
	if err != nil || r.From != "b" || via != "127.0.0.1" {
		t.Fatal(r, via, err)
	}
	if len(got) != 1 || got[0].From != "a" {
		t.Fatalf("对方应收到 a 的心跳：%v", got)
	}
	if _, _, err := c.Ask(context.Background(), []string{"127.0.0.1"}, nil); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Error("只查询时不应当成心跳")
	}

	_, _, err = NewClient(NewSealer("other"), port).Ask(context.Background(), []string{"127.0.0.1"}, &Report{From: "x"})
	if f := failureOf(t, err); f != Rejected || len(got) != 1 {
		t.Errorf("密钥不同应被拒绝，得到 %s", f)
	}
}

func TestFailureKinds(t *testing.T) {
	s := NewSealer("k")
	ln, err := net.Listen("tcp", "127.0.0.1:0") // 只监听不处理，和假死的机器表现一样
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_, _, err = NewClient(s, port).Ask(context.Background(), []string{"127.0.0.1"}, nil)
	if f := failureOf(t, err); f != Hung {
		t.Errorf("只连不回应该是 hung，得到 %s", f)
	}
	ln.Close()
	_, _, err = NewClient(s, port).Ask(context.Background(), []string{"127.0.0.1"}, nil)
	if f := failureOf(t, err); f != Refused {
		t.Errorf("没人监听应该是 refused，得到 %s", f)
	}
}

// 录下旧响应再放出来，不能冒充对方还活着。
func TestOldResponseIsUseless(t *testing.T) {
	s := NewSealer("k")
	old, err := s.seal(&Report{From: "b"}, responseBind([]byte(strings.Repeat("1", 12))))
	if err != nil {
		t.Fatal(err)
	}
	port := serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(old) }))
	_, _, err = NewClient(s, port).Ask(context.Background(), []string{"127.0.0.1"}, nil)
	if f := failureOf(t, err); f != Rejected {
		t.Errorf("旧响应应被拒绝，得到 %s", f)
	}
}

func TestGarbageRequests(t *testing.T) {
	h := Handler(NewSealer("k"), func(*Report) { t.Error("不该接受") }, func() *Report { return &Report{} })
	for _, body := range []string{"", "x", strings.Repeat("y", 100)} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/", strings.NewReader(body)))
		if w.Code != http.StatusForbidden || w.Body.Len() != 0 {
			t.Errorf("%q：%d %q", body, w.Code, w.Body)
		}
	}
}
