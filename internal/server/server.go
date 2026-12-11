// Package server 提供模拟器的 HTTP 服务：微信支付 APIv3 接口、控制 API 与网页控制台。
package server

import (
	"net/http"
	"strings"
	"time"

	"github.com/puppyhe/wxpay-sim/internal/sim"
)

// Server 是模拟器的 HTTP 服务。
type Server struct {
	store      *sim.Store
	dispatcher *sim.Dispatcher
	mux        *http.ServeMux
	startedAt  time.Time
	version    string
}

// New 创建服务，并开始投递上次运行时没有投递成功的回调。
func New(st *sim.Store, version string) *Server {
	s := &Server{
		store:      st,
		dispatcher: sim.NewDispatcher(st),
		mux:        http.NewServeMux(),
		startedAt:  time.Now(),
		version:    version,
	}
	s.dispatcher.Start()
	s.registerMockAPI()
	return s
}

// Handler 返回完整的 HTTP 处理器。
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v3/") {
			s.handleV3(w, r)
			return
		}
		s.mux.ServeHTTP(w, r)
	})
}

// Close 停止回调投递并把状态落盘。
func (s *Server) Close() {
	s.dispatcher.Stop()
	s.store.Close()
}

// baseURL 是项目与浏览器访问模拟器使用的基础地址。
func (s *Server) baseURL(r *http.Request) string {
	if b := s.store.Settings().PublicBaseURL; b != "" {
		return b
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}
