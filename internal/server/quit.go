package server

import (
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"time"
)

// handleQuit は、WEB設定画面の「終了」（Issue #22）。システムトレイの「終了」と同じ QuitFunc を呼ぶ。
//
// キッティングでタスクバーを消した端末では、トレイを操作できないため、設定画面から終了できるようにする。
// サーバーは 0.0.0.0 で待ち受け、CORS も * のため、同じ PC（ループバック）からの要求で、
// 別のサイトのページから送られたものでないときだけ受け付ける。
func (s *Server) handleQuit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isLoopbackRequest(r) {
		http.Error(w, "forbidden: quit is only allowed from this computer", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if s.QuitFunc == nil {
		json.NewEncoder(w).Encode(map[string]bool{"success": false})
		return
	}
	json.NewEncoder(w).Encode(map[string]bool{"success": true})
	go func() {
		// 応答を返し切ってから終了する。
		time.Sleep(200 * time.Millisecond)
		s.QuitFunc()
	}()
}

// isLoopbackRequest は、同じ PC からの要求か（接続元がループバックで、Origin があればそれもループバック）。
func isLoopbackRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}
