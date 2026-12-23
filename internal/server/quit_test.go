package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHandleQuit(t *testing.T) {
	cases := []struct {
		name       string
		method     string
		remote     string
		origin     string
		wantStatus int
		wantQuit   bool
	}{
		{"同じPCの設定画面から", http.MethodPost, "127.0.0.1:50000", "http://localhost:8090", http.StatusOK, true},
		{"同じPC・Originなし", http.MethodPost, "[::1]:50000", "", http.StatusOK, true},
		{"別のPCから", http.MethodPost, "192.168.1.20:50000", "", http.StatusForbidden, false},
		{"同じPCの別のサイトのページから", http.MethodPost, "127.0.0.1:50000", "https://example.com", http.StatusForbidden, false},
		{"GETは受け付けない", http.MethodGet, "127.0.0.1:50000", "", http.StatusMethodNotAllowed, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			quit := make(chan struct{}, 1)
			s := &Server{QuitFunc: func() { quit <- struct{}{} }}
			req := httptest.NewRequest(c.method, "/api/quit", nil)
			req.RemoteAddr = c.remote
			if c.origin != "" {
				req.Header.Set("Origin", c.origin)
			}
			rec := httptest.NewRecorder()
			s.handleQuit(rec, req)
			if rec.Code != c.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, c.wantStatus)
			}
			select {
			case <-quit:
				if !c.wantQuit {
					t.Fatal("quit was called")
				}
			case <-time.After(500 * time.Millisecond):
				if c.wantQuit {
					t.Fatal("quit was not called")
				}
			}
		})
	}
}
