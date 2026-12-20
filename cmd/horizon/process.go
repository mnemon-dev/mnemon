package horizon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-systemd/v22/daemon"
	"github.com/gofrs/flock"
	"golang.org/x/sync/errgroup"
)

const (
	dataRootLockName    = ".horizon-serve.lock"
	minWatchdogInterval = 2 * time.Second
)

type managedServer interface {
	Handler() http.Handler
	AdminHandler() http.Handler
	HTTPServer(addr string) *http.Server
	Run(ctx context.Context, ready func()) error
	Heartbeat() time.Time
	Drain()
	WaitDrained(ctx context.Context) error
	CancelRequests()
	RequestsInFlight() int64
	CloseWithin(ctx context.Context) error
	SettleHolds(ctx context.Context) error
}

type processHooks struct {
	shutdownGrace        time.Duration
	cancelGrace          time.Duration
	settleGrace          time.Duration
	adminRetry           time.Duration
	inspectShutdownGrace time.Duration
	inspectCancelGrace   time.Duration
	inspectSettleGrace   time.Duration
	watchdogTicker       func(time.Duration) (<-chan time.Time, func())
	sdNotify             func(string) error
}

func defaultProcessHooks() processHooks {
	return processHooks{
		shutdownGrace:        30 * time.Second,
		cancelGrace:          5 * time.Second,
		settleGrace:          5 * time.Second,
		adminRetry:           5 * time.Second,
		inspectShutdownGrace: 30 * time.Second,
		inspectCancelGrace:   5 * time.Second,
		inspectSettleGrace:   5 * time.Second,
		watchdogTicker: func(d time.Duration) (<-chan time.Time, func()) {
			ticker := time.NewTicker(d)
			return ticker.C, ticker.Stop
		},
		sdNotify: func(state string) error {
			_, err := daemon.SdNotify(false, state)
			return err
		},
	}
}

func lockDataRoot(root, name string) (*flock.Flock, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	lock := flock.New(filepath.Join(root, dataRootLockName))
	locked, err := lock.TryLock()
	if err != nil {
		return nil, fmt.Errorf("lock %s: %w", lock.Path(), err)
	}
	if !locked {
		return nil, fmt.Errorf("another %s holds %s", name, lock.Path())
	}
	return lock, nil
}

func newAdminHTTPServer(handler http.Handler, log *slog.Logger) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelError),
	}
}

type serverProcess struct {
	name                          string
	server                        managedServer
	hooks                         processHooks
	log                           *slog.Logger
	public                        *http.Server
	admin                         *http.Server
	adminAddr                     string
	publicListener, adminListener net.Listener
	watchdog                      time.Duration
	watchdogDone                  chan struct{}
}

func newServerProcess(server managedServer, options serveOptions, log *slog.Logger, watchdog time.Duration, hooks processHooks) (*serverProcess, error) {
	p := &serverProcess{
		name:     options.name,
		server:   server,
		hooks:    hooks,
		log:      log,
		public:   server.HTTPServer(options.listen),
		watchdog: watchdog,
	}
	var err error
	if p.publicListener, err = net.Listen("tcp", options.listen); err != nil {
		return nil, err
	}
	p.logf(slog.LevelInfo, "%s listening on %s", p.name, p.publicListener.Addr())
	if options.adminListen != "" {
		p.admin, p.adminAddr = newAdminHTTPServer(server.AdminHandler(), log), options.adminListen
		if p.adminListener, err = net.Listen("tcp", options.adminListen); err != nil {
			p.logf(slog.LevelWarn, "%s: --admin-listen: %v; serving without the admin listener and binding it again every %s", p.name, err, hooks.adminRetry)
		} else {
			p.logf(slog.LevelInfo, "%s admin listening on %s", p.name, p.adminListener.Addr())
		}
	}
	return p, nil
}

func (p *serverProcess) logf(level slog.Level, format string, args ...any) {
	p.log.Log(context.Background(), level, fmt.Sprintf(format, args...))
}

func (p *serverProcess) notify(state string) {
	if err := p.hooks.sdNotify(state); err != nil {
		p.logf(slog.LevelWarn, "%s: telling systemd %s failed: %v", p.name, state, err)
	}
}

func (p *serverProcess) serve(ctx context.Context, stopSignals func()) error {
	defer p.publicListener.Close()
	if p.adminListener != nil {
		defer p.adminListener.Close()
	}
	sup := newSupervisor()
	work, stopWork := context.WithCancel(context.Background())
	defer stopWork()
	watch, stopWatch := context.WithCancel(context.Background())
	defer stopWatch()
	admin, stopAdmin := context.WithCancel(context.Background())
	defer stopAdmin()
	if p.start(sup, work, watch, admin) == nil {
		p.notify(daemon.SdNotifyReady)
		select {
		case <-ctx.Done():
			p.logf(slog.LevelInfo, "%s: shutting down", p.name)
		case <-sup.failed.Done():
			p.logf(slog.LevelError, "%s: %v; shutting down", p.name, sup.err())
		}
	}
	stopSignals()
	cut := p.shutdown(sup, stopWork, stopWatch, stopAdmin)
	return errors.Join(sup.err(), cut)
}

func (p *serverProcess) start(sup *supervisor, work, watch, admin context.Context) error {
	err := sup.start("background work", func(ready func()) error {
		if err := p.server.Run(work, ready); err != nil {
			return err
		}
		if work.Err() == nil {
			return errors.New("it stopped before the shutdown")
		}
		return nil
	})
	switch {
	case err != nil || p.admin == nil:
	case p.adminListener != nil:
		err = sup.start("admin server", serveHTTP(p.admin, p.adminListener))
	default:
		err = sup.start("admin server", p.bindAdmin(admin))
	}
	if err == nil {
		err = sup.start("public server", serveHTTP(p.public, p.publicListener))
	}
	if err == nil && p.watchdog > 0 {
		done := make(chan struct{})
		p.watchdogDone = done
		err = sup.start("watchdog", func(ready func()) error {
			defer close(done)
			ready()
			live := func(ctx context.Context) error { return serverLive(ctx, p.server, p.watchdog) }
			runWatchdog(watch, p.watchdog, live, p.notify, p.log, p.name, p.hooks.watchdogTicker)
			return nil
		})
	}
	return err
}

func serveHTTP(server *http.Server, listener net.Listener) func(ready func()) error {
	return func(ready func()) error {
		ready()
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

func (p *serverProcess) bindAdmin(ctx context.Context) func(ready func()) error {
	return func(ready func()) error {
		ready()
		retry := time.NewTicker(p.hooks.adminRetry)
		defer retry.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-retry.C:
			}
			listener, err := net.Listen("tcp", p.adminAddr)
			if err != nil {
				continue
			}
			p.logf(slog.LevelInfo, "%s admin listening on %s", p.name, listener.Addr())
			return serveHTTP(p.admin, listener)(func() {})
		}
	}
}

func (p *serverProcess) shutdown(sup *supervisor, stopWork, stopWatch, stopAdmin context.CancelFunc) error {
	graceEnd := time.Now().Add(p.hooks.shutdownGrace)
	end := graceEnd.Add(p.hooks.cancelGrace)
	stopWatch()
	if p.watchdogDone != nil {
		<-p.watchdogDone
	}
	p.notify(daemon.SdNotifyStopping)
	p.server.Drain()
	grace, endGrace := context.WithDeadline(context.Background(), graceEnd)
	defer endGrace()
	var cut []error
	requestsLeft := false
	if err := p.public.Shutdown(grace); errors.Is(err, context.DeadlineExceeded) {
		requestsLeft = true
	} else if err != nil {
		p.logf(slog.LevelWarn, "%s: closing the public listener: %v", p.name, err)
	}
	if err := p.server.WaitDrained(grace); err != nil {
		p.logf(slog.LevelWarn, "%s: the %s grace has ended with %v; cutting them: their saved batches stay, and they resume after a restart", p.name, p.hooks.shutdownGrace, err)
		cut = append(cut, fmt.Errorf("cut at the end of the %s grace: %w", p.hooks.shutdownGrace, err))
	}
	stopWork()
	if requestsLeft {
		running := requestCount(p.server.RequestsInFlight())
		p.logf(slog.LevelWarn, "%s: the %s grace has ended with %s still running; canceling them", p.name, p.hooks.shutdownGrace, running)
		p.server.CancelRequests()
		final, endFinal := context.WithDeadline(context.Background(), end)
		if p.public.Shutdown(final) != nil {
			p.logf(slog.LevelError, "%s: requests still running %s after they were canceled; closing their connections", p.name, p.hooks.cancelGrace)
			p.public.Close()
		}
		endFinal()
		cut = append(cut, fmt.Errorf("canceled at the end of the %s grace: %s still running", p.hooks.shutdownGrace, running))
	}
	if p.admin != nil {
		stopAdmin()
		p.admin.Close()
	}
	if stuck := sup.wait(end); len(stuck) > 0 {
		p.logf(slog.LevelError, "%s: %s did not stop by the end of the shutdown", p.name, strings.Join(stuck, ", "))
		cut = append(cut, fmt.Errorf("did not stop: %s", strings.Join(stuck, ", ")))
	}
	closing, endClosing := context.WithDeadline(context.Background(), end)
	defer endClosing()
	var closeErr error
	switch {
	case !closeBy(func() error { closeErr = p.server.CloseWithin(closing); return closeErr }, end.Add(p.hooks.settleGrace)):
		p.logf(slog.LevelError, "%s: closing the stores and models did not finish %s after the end of the shutdown; exiting while model requests settle", p.name, p.hooks.settleGrace)
		cut = append(cut, fmt.Errorf("closing the stores and models did not finish %s after the end of the shutdown", p.hooks.settleGrace))
	case closeErr != nil:
		p.logf(slog.LevelWarn, "%s: %v", p.name, closeErr)
		cut = append(cut, closeErr)
	}
	return errors.Join(cut...)
}

func requestCount(n int64) string {
	if n == 1 {
		return "1 request"
	}
	return fmt.Sprintf("%d requests", n)
}

func closeBy(closer func() error, deadline time.Time) bool {
	closed := make(chan struct{})
	go func() {
		_ = closer()
		close(closed)
	}()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-closed:
		return true
	case <-timer.C:
		return false
	}
}

type supervisor struct {
	group   *errgroup.Group
	failed  context.Context
	mu      sync.Mutex
	running []string
	first   error
}

func newSupervisor() *supervisor {
	group, failed := errgroup.WithContext(context.Background())
	return &supervisor{group: group, failed: failed}
}

func (s *supervisor) start(name string, run func(ready func()) error) error {
	ready, exited := make(chan struct{}), make(chan error, 1)
	var once sync.Once
	s.mu.Lock()
	s.running = append(s.running, name)
	s.mu.Unlock()
	s.group.Go(func() error {
		err := run(func() { once.Do(func() { close(ready) }) })
		select {
		case <-ready:
		default:
			if err == nil {
				err = errors.New("it stopped before it was ready")
			}
		}
		if err != nil {
			err = fmt.Errorf("%s: %w", name, err)
		}
		s.exited(name, err)
		exited <- err
		return err
	})
	select {
	case <-ready:
		return nil
	case err := <-exited:
		return err
	}
}

func (s *supervisor) exited(name string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running = slices.DeleteFunc(s.running, func(running string) bool { return running == name })
	if s.first == nil {
		s.first = err
	}
}

func (s *supervisor) err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.first
}

func (s *supervisor) wait(deadline time.Time) []string {
	done := make(chan struct{})
	go func() {
		_ = s.group.Wait()
		close(done)
	}()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		s.mu.Lock()
		defer s.mu.Unlock()
		return slices.Clone(s.running)
	}
}

func runWatchdog(ctx context.Context, interval time.Duration, live func(context.Context) error, notify func(state string), log *slog.Logger, name string, makeTicker func(time.Duration) (<-chan time.Time, func())) {
	ticks, stop := makeTicker(interval / 2)
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
		probe, cancel := context.WithTimeout(ctx, interval/4)
		err := live(probe)
		cancel()
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			log.Warn(fmt.Sprintf("%s watchdog: no ping: %v", name, err))
		default:
			notify(daemon.SdNotifyWatchdog)
		}
	}
}

func serverLive(ctx context.Context, server managedServer, interval time.Duration) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "/health", nil)
	if err != nil {
		return err
	}
	health := &probeResponse{header: http.Header{}}
	server.Handler().ServeHTTP(health, request)
	if health.status != http.StatusOK {
		return fmt.Errorf("/health answered %d", health.status)
	}
	beat := server.Heartbeat()
	if beat.IsZero() {
		return errors.New("the background work has not ticked")
	}
	if age := time.Since(beat); age > interval {
		return fmt.Errorf("the background work last ticked %s ago", age.Round(time.Millisecond))
	}
	return nil
}

type probeResponse struct {
	header http.Header
	status int
}

func (r *probeResponse) Header() http.Header { return r.header }
func (r *probeResponse) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
}
func (r *probeResponse) Write(body []byte) (int, error) {
	r.WriteHeader(http.StatusOK)
	return len(body), nil
}
