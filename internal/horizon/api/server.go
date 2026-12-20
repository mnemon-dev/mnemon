package api

import (
	"context"
	"net/http"
	"time"

	hzllm "github.com/mnemon-dev/mnemon/internal/horizon/llm"
	"github.com/mnemon-dev/mnemon/internal/horizon/workspace"
)

type ConsolidationMode = workspace.ConsolidationMode

const (
	ConsolidationOff        = workspace.ConsolidationOff
	ConsolidationOnAdd      = workspace.ConsolidationOnAdd
	ConsolidationBackground = workspace.ConsolidationBackground
	MinAdminTokenLength     = workspace.MinAdminTokenLength
)

type ServerConfig = workspace.ServerConfig
type AdminStatus = workspace.AdminStatus
type SchedulerStatus = workspace.SchedulerStatus

type Server struct {
	engine *workspace.Server
}

func NewServer(config ServerConfig) (*Server, error) {
	workspace.EnsureProductIndexDefaults(&config.MemoryConfig)
	engine, err := workspace.NewServer(config)
	if err != nil {
		return nil, err
	}
	s := &Server{engine: engine}
	engine.SetHandler(s.routes())
	return s, nil
}

func (s *Server) Engine() *workspace.Server                                   { return s.engine }
func (s *Server) Handler() http.Handler                                       { return s.engine.Handler() }
func (s *Server) AdminHandler() http.Handler                                  { return s.engine.AdminHandler() }
func (s *Server) HTTPServer(addr string) *http.Server                         { return s.engine.HTTPServer(addr) }
func (s *Server) Close() error                                                { return s.engine.Close() }
func (s *Server) CloseWithin(ctx context.Context) error                       { return s.engine.CloseWithin(ctx) }
func (s *Server) SettleHolds(ctx context.Context) error                       { return s.engine.SettleHolds(ctx) }
func (s *Server) Run(ctx context.Context, ready func()) error                 { return s.engine.Run(ctx, ready) }
func (s *Server) Heartbeat() time.Time                                        { return s.engine.Heartbeat() }
func (s *Server) Drain()                                                      { s.engine.Drain() }
func (s *Server) WaitDrained(ctx context.Context) error                       { return s.engine.WaitDrained(ctx) }
func (s *Server) CancelRequests()                                             { s.engine.CancelRequests() }
func (s *Server) RequestsInFlight() int64                                     { return s.engine.RequestsInFlight() }
func (s *Server) Accounts(ctx context.Context) ([]hzllm.BudgetAccount, error) { return s.engine.Accounts(ctx) }

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	s.engine.MountHealthRoutes(mux)
	mux.HandleFunc("GET /ready", s.engine.ServeReady)
	s.engine.RegisterPrimitiveRoutes(mux)
	s.engine.RegisterOperationRoutes(mux, "/v1/operations", false)
	if s.engine.Config().AdminToken != "" {
		mux.Handle("/v1/admin/", s.engine.AdminHandler())
	} else {
		mux.HandleFunc("/v1/admin/", func(w http.ResponseWriter, r *http.Request) {
			if workspace.RejectRestrictedUserToken(w, r) {
				return
			}
			workspace.WriteError(w, http.StatusNotFound, "not found")
		})
	}
	s.engine.MountNotFound(mux)
	return s.engine.WrapHandler(mux)
}
