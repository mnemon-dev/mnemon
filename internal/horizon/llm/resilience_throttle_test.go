package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// These tests hold the resilience layer to rulings R65 and R67, from Task
// 16's review: a provider that rejects the credential or the balance is
// counted, so that it pages (R65), and a 429 without Retry-After is waited
// out patiently by the calls a Search waits for (R67). The settlement of the
// panic path (R63) is here too.

// R65: a refusal of the credential or the balance (401, 402, 403: a wrong or
// revoked key, an empty balance) is a rejection. As before it is not
// retried and it is no breaker failure, however many come in a row; its
// attempt's outcome is "rejected", its reservation is released, and its
// error says the status, never the body. The providers count their
// rejections by kind (Models.Rejections, /admin/status's rejectedByKind),
// from 0 for every kind among the models.
func TestRejectedIsCountedAndNotRetried(t *testing.T) {
	// What DeepSeek answers when the balance is spent; the body is not read.
	const body = `{"error":{"message":"Insufficient Balance","type":"unknown_error","param":null,"code":"invalid_request_error"}}`
	var mu sync.Mutex
	status := http.StatusUnauthorized
	answer := func(_ int, w http.ResponseWriter) {
		mu.Lock()
		code := status
		mu.Unlock()
		w.WriteHeader(code)
		io.WriteString(w, body)
	}
	answerWith := func(code int) {
		mu.Lock()
		defer mu.Unlock()
		status = code
	}
	deepseekEndpoint, jevEndpoint := newEndpoint(t, answer), newEndpoint(t, answer)
	deepseek, deepseekBudget := deepseekOn(t, deepseekEndpoint, ModelConfig{}, nil)
	jev, jevBudget := jevOn(t, jevEndpoint, ModelConfig{})
	models := Models{Planner: deepseek, Judge: jev}
	log := &attemptLog{}
	models.Observe(log)
	if got := models.Rejections(); fmt.Sprint(got) != fmt.Sprint(map[string]int64{"deepseek": 0, "jev": 0}) {
		t.Fatal("before any call:", got)
	}
	questions := map[string]Question{"a": binary("Relevant?")}
	calls := 0
	// Each code in each class, twice: 18 rejections in a row per provider.
	for range 2 {
		for _, class := range []CallClass{Interactive, Flush, Background} {
			for _, code := range []int{http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden} {
				answerWith(code)
				ctx := WithCallClass(context.Background(), class)
				_, _, completionErr := deepseek.Complete(ctx, "s", "p")
				_, _, decisionErr := jev.Decide(ctx, "evidence", questions)
				calls++
				for kind, err := range map[string]error{"deepseek": completionErr, "jev": decisionErr} {
					if err == nil || !errors.Is(err, ErrModelUnavailable) || !strings.Contains(err.Error(), fmt.Sprintf("model HTTP %d", code)) ||
						strings.Contains(err.Error(), "Insufficient Balance") || strings.Contains(err.Error(), "attempts") {
						t.Fatal(kind, class, code, err)
					}
				}
				// One attempt each: nothing was retried.
				if deepseekEndpoint.requests() != calls || jevEndpoint.requests() != calls {
					t.Fatal(class, code, "requests", deepseekEndpoint.requests(), jevEndpoint.requests(), "for", calls, "calls")
				}
				if got := models.Rejections(); len(got) != 2 || got["deepseek"] != int64(calls) || got["jev"] != int64(calls) {
					t.Fatal(class, code, got, "after", calls, "calls")
				}
			}
		}
	}
	events := log.seen()
	if len(events) != 2*calls {
		t.Fatal(len(events), "events for", 2*calls, "attempts")
	}
	for _, e := range events {
		if e.Outcome != "rejected" || e.Attempt != 1 || e.Retried || e.Status < http.StatusUnauthorized || e.Status > http.StatusForbidden {
			t.Fatal(e)
		}
	}
	// Neither breaker moved: closed, no failure counted, no trip.
	for _, p := range []*Provider{deepseek, jev} {
		if p.breaker.state() != BreakerClosed || p.breaker.cb.Metrics().Failures() != 0 || p.breaker.trips.Load() != 0 {
			t.Fatal(p.config.Kind, p.breaker.state(), p.breaker.cb.Metrics().Failures(), p.breaker.trips.Load())
		}
	}
	// A refusal costs nothing: every reservation was released.
	for kind, budget := range map[string]*Budget{"deepseek": deepseekBudget, "jev": jevBudget} {
		if held, spent := accountHeld(t, budget, kind); !near(held, 0) || spent != 0 {
			t.Fatal(kind, "held", held, "spent", spent)
		}
	}
	// Another refusal is no rejection: a 400 is about the request.
	answerWith(http.StatusBadRequest)
	if _, _, err := deepseek.Complete(context.Background(), "s", "p"); err == nil || errors.Is(err, ErrModelUnavailable) {
		t.Fatal(err)
	}
	if events = log.seen(); events[len(events)-1].Outcome != "failed" || models.Rejections()["deepseek"] != int64(calls) {
		t.Fatal(events[len(events)-1], models.Rejections())
	}
	// A kind's providers add up; models of no provider count nothing (an
	// empty map, not nil).
	second, _ := deepseekOn(t, deepseekEndpoint, ModelConfig{}, nil)
	answerWith(http.StatusPaymentRequired)
	if _, _, err := second.Complete(context.Background(), "s", "p"); err == nil {
		t.Fatal("a 402 answered")
	}
	if got := (Models{Planner: deepseek, Judge: jev, Consolidator: second}).Rejections(); len(got) != 2 || got["deepseek"] != int64(calls)+1 || got["jev"] != int64(calls) {
		t.Fatal(got)
	}
	if got := (Models{Planner: completeFunc(nil)}).Rejections(); got == nil || len(got) != 0 {
		t.Fatalf("got %#v", got)
	}
}

// patiently scales p's patient throttling down by 20, in the classes that
// have it, and fixes its jitter draw at u. The k-th throttled retry then
// waits 100 ms × 2^(k−1) × (0.75 + 0.25u), for 2 s × 2^(k−1) × U[0.75, 1.0],
// and the throttled retries wait 1.5 s in all at most, for 30 s. The class's
// own backoff is a millisecond, so each wait is its jittered floor: at u =
// 0.5, 87.5, 175, 350 and 700 ms.
func patiently(p *Provider, u float64) {
	quickRetries(p)
	p.random = func() float64 { return u }
	for class := range p.policies {
		if p.policies[class].throttledRetries > 0 {
			p.policies[class].throttleFloor, p.policies[class].maxThrottleWait = 100*time.Millisecond, 1500*time.Millisecond
		}
	}
}

// impatient makes p retry a 429 without Retry-After as one of its attempts,
// in every class, as before patient throttling (R67): a test of one attempt
// a call (MaxAttempts 1) that answers 429 makes one attempt.
func impatient(p *Provider) {
	for class := range p.policies {
		p.policies[class].throttledRetries = 0
	}
}

// endless is a throttleStorm that never passes.
const endless = math.MaxInt

// throttleStorm is an endpoint that answers 429, without Retry-After, to its
// first refusals requests, and deepseekReply after them. It counts requests
// and not time, so that a slow host meets the same storm.
func throttleStorm(t *testing.T, refusals int) *endpoint {
	t.Helper()
	return newEndpoint(t, func(n int, w http.ResponseWriter) {
		if n <= refusals {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		io.WriteString(w, deepseekReply)
	})
}

// plannedWaits asks a call of class, refused every time with a 429 that names
// no wait, for the wait before each of its retries, up to where it stops
// (modelCall.stop). Nothing is sent and nothing waits, so the real constants
// can be held exactly, however slow the host.
func plannedWaits(ctx context.Context, p *Provider, class CallClass) []time.Duration {
	c := &modelCall[completionReply]{ctx: ctx, p: p, policy: &p.policies[class]}
	c.last = flightResult[completionReply]{status: http.StatusTooManyRequests, retry: true, err: &statusError{code: http.StatusTooManyRequests}}
	var waits []time.Duration
	for c.attempts = 1; len(waits) < 10 && !c.stop(); c.attempts++ {
		waits = append(waits, c.delay)
	}
	return waits
}

// await receives from ch. Its timeout only ends a test whose call hangs.
func await[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(30 * time.Second):
		t.Fatal("the call went on")
		panic("unreachable")
	}
}

// R67 and R71: an Interactive or a Flush call refused with 429 and no
// Retry-After waits it out patiently. Its k-th throttled retry waits
// max(the class's backoff, 2 s × 2^(k−1) × U[0.75, 1.0]): a jittered floor
// of at most 2, 4, 8 and 16 s, or the class's backoff when that is longer;
// the jitter keeps calls throttled together from retrying in step.
// It makes up to 5 of them, which are not among the class's attempts, and
// waits 30 s in all at most per call, never past the caller's deadline; a
// caller that gives up during a wait ends it at once. A Retry-After of 0, an
// invalid one or one already past names no wait. Any other Retry-After is
// waited as before, within the class's attempts, and Background calls keep
// their policy. The breaker never counts a 429 (R59).
func TestPatientThrottleWithoutRetryAfter(t *testing.T) {
	if throttledRetries != 5 || throttleFloor != 2*time.Second || maxThrottleWait != 30*time.Second || throttleJitter != 0.25 {
		t.Fatal(throttledRetries, throttleFloor, maxThrottleWait, throttleJitter)
	}
	// The policies: a model's maxAttempts leaves the throttled retries alone.
	p, err := NewProvider(ModelConfig{Kind: "local", Model: "m", BaseURL: "http://127.0.0.1:1/v1", MaxAttempts: 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for class, want := range map[CallClass]struct {
		retries      int
		floor, total time.Duration
	}{
		Interactive: {5, 2 * time.Second, 30 * time.Second},
		Flush:       {5, 2 * time.Second, 30 * time.Second},
		Background:  {}, // as it was: a 429 is one of its attempts
	} {
		policy := p.policies[class]
		if policy.maxAttempts != 2 || policy.throttledRetries != want.retries || policy.throttleFloor != want.floor || policy.maxThrottleWait != want.total {
			t.Fatal(class, policy.maxAttempts, policy.throttledRetries, policy.throttleFloor, policy.maxThrottleWait)
		}
	}
	const ms, s = time.Millisecond, time.Second
	t.Run("the waits", func(t *testing.T) {
		// With the real constants. In a storm from the call's first attempt
		// the k-th throttled retry is the call's k-th retry. It waits
		// 2 s × 2^(k−1) × (0.75 + 0.25 × the draw): three quarters of that at
		// the lowest draw, seven eighths at the middle one, and less than all
		// of it at any draw, so 2, 4, 8 and 16 s are upper bounds. That holds
		// in both classes, whose backoff (Interactive 0.5 s → 8 s, Flush 2 s →
		// 60 s) is then never longer.
		for _, class := range []CallClass{Interactive, Flush} {
			policy := p.policies[class]
			for random, waits := range map[float64][]time.Duration{
				0:   {1500 * ms, 3 * s, 6 * s, 12 * s, 24 * s},
				0.5: {1750 * ms, 3500 * ms, 7 * s, 14 * s, 28 * s},
			} {
				for k, want := range waits {
					if got := policy.throttleDelay(k+1, k+1, random); got != want {
						t.Error(class, "throttled retry", k+1, "random", random, got, "want", want)
					}
				}
			}
			total := time.Duration(0)
			for k, bound := range []time.Duration{2 * s, 4 * s, 8 * s, 16 * s, 32 * s} {
				got := policy.throttleDelay(k+1, k+1, 0.999)
				if got >= bound || got < bound*999/1000 {
					t.Error(class, "throttled retry", k+1, "at the highest draw", got, "bound", bound)
				}
				if k < 4 {
					total += got
				}
			}
			// The 30 s still fit four at any draw, and never five: the lowest
			// five waits add up to 46.5 s.
			if total > maxThrottleWait {
				t.Error(class, "four waits", total)
			}
		}
		// The class's backoff, a full jitter, wins when it is longer: a Flush
		// call whose first two attempts drew 503s, throttled at its third,
		// waits the longer of a random part of its third backoff (8 s) and its
		// first floor jittered (1.5 s to 2 s).
		flush := p.policies[Flush]
		for random, want := range map[float64]time.Duration{0: 1500 * ms, 0.125: 1562500 * time.Microsecond, 0.5: 4 * s, 0.75: 6 * s} {
			if got := flush.throttleDelay(3, 1, random); got != want {
				t.Error("random", random, got, "want", want)
			}
		}
		// A provider's draws come from the shared source, unless a test fixes
		// them.
		draws := map[float64]bool{}
		for range 50 {
			if u := p.jitter(); u < 0 || u >= 1 {
				t.Fatal(u)
			} else {
				draws[u] = true
			}
		}
		if p.random != nil || len(draws) < 2 {
			t.Error("the provider's draws are not random:", len(draws))
		}
	})

	// Calls, with the waits scaled down by 20 and the draw fixed at 0.5
	// (patiently): the 30 s are 1.5 s, and the throttled retries wait 87.5,
	// 175, 350 and 700 ms. Which waits a call plans, and where it stops, is
	// held exactly by plannedWaits; a call that waits for real is held only to
	// what a slow host cannot change.
	middle := []time.Duration{87500 * time.Microsecond, 175 * ms, 350 * ms, 700 * ms}
	closed := func(t *testing.T, p *Provider) {
		t.Helper()
		if p.breaker.state() != BreakerClosed || p.breaker.cb.Metrics().Failures() != 0 || p.breaker.trips.Load() != 0 {
			t.Fatal("the throttling moved the breaker:", p.breaker.state(), p.breaker.cb.Metrics().Failures(), p.breaker.trips.Load())
		}
	}
	// nothingHeld checks that the call's refusals cost nothing and that no
	// reservation is held; spent is what the replies cost.
	nothingHeld := func(t *testing.T, budget *Budget, spent float64) {
		t.Helper()
		if held, got := accountHeld(t, budget, "deepseek"); !near(held, 0) || !near(got, spent) {
			t.Fatal("held", held, "spent", got, "want", spent)
		}
	}
	// waited checks the requests' gaps: each the wait of its throttled retry
	// at least, for a timer never fires early. A slow host only adds to a gap,
	// by any amount, so there is no bound above.
	waited := func(t *testing.T, e *endpoint, waits ...time.Duration) {
		t.Helper()
		if e.requests() != len(waits)+1 {
			t.Fatal(e.requests(), "requests, want", len(waits)+1)
		}
		for i, wait := range waits {
			if gap := e.arrived(i + 1).Sub(e.arrived(i)); gap < wait {
				t.Fatal("throttled retry", i+1, "waited", gap, "want", wait)
			}
		}
	}
	for _, class := range []CallClass{Interactive, Flush} {
		t.Run(class.String(), func(t *testing.T) {
			ctx := WithCallClass(context.Background(), class)
			// call makes one call to e on a provider of its own whose waits
			// are scaled (patiently).
			call := func(t *testing.T, e *endpoint) (*Provider, *Budget, *attemptLog, error) {
				t.Helper()
				p, budget := deepseekOn(t, e, ModelConfig{}, nil)
				patiently(p, 0.5)
				log := &attemptLog{}
				Models{Planner: p}.Observe(log)
				_, _, err := p.Complete(ctx, "s", "p")
				return p, budget, log, err
			}
			// anHour makes p's first throttled retry wait 52.5 minutes, longer
			// than any host is slow.
			anHour := func(p *Provider) {
				p.policies[class].throttleFloor, p.policies[class].maxThrottleWait = time.Hour, 100*time.Hour
			}

			t.Run("the waits a call plans", func(t *testing.T) {
				p := localOn(t, throttleStorm(t, endless), ModelConfig{})
				planned := func(ctx context.Context, draw float64, want ...time.Duration) {
					t.Helper()
					p.random = func() float64 { return draw }
					if got := plannedWaits(ctx, p, class); !slices.Equal(got, want) {
						t.Error("at draw", draw, "planned", got, "want", want)
					}
				}
				// With the real constants. Three waits outlast a storm of 12 s
				// (12.25 s) and four one of 20 s (26.25 s). A fifth would wait
				// 28 s more, past the 30 s: a storm of 40 s fails the call.
				planned(ctx, 0.5, 1750*ms, 3500*ms, 7*s, 14*s)
				// At the lowest draw the waits are three quarters, 22.5 s in
				// all, and the 30 s still do not fit a fifth, of 24 s.
				planned(ctx, 0, 1500*ms, 3*s, 6*s, 12*s)
				// Five at most, however long they may wait in all.
				p.policies[class].maxThrottleWait = time.Hour
				planned(ctx, 0.5, 1750*ms, 3500*ms, 7*s, 14*s, 28*s)
				// None that would end past the caller's deadline: of 52.5, 105
				// and 210 minutes, the third.
				anHour(p)
				short, cancel := context.WithTimeout(ctx, 3*time.Hour)
				defer cancel()
				planned(short, 0.5, 52*time.Minute+30*s, 105*time.Minute)
			})
			t.Run("three throttled retries carry a call past three refusals", func(t *testing.T) {
				e := throttleStorm(t, 3)
				p, budget, log, err := call(t, e)
				if err != nil || log.outcomes() != "throttled throttled throttled ok" {
					t.Fatal(err, log.outcomes())
				}
				waited(t, e, middle[:3]...)
				closed(t, p)
				nothingHeld(t, budget, deepseekReplyCNY)
			})
			t.Run("four throttled retries carry a call past four refusals", func(t *testing.T) {
				e := throttleStorm(t, 4)
				p, _, log, err := call(t, e)
				if err != nil || log.outcomes() != "throttled throttled throttled throttled ok" {
					t.Fatal(err, log.outcomes())
				}
				waited(t, e, middle...)
				// A call that waited each planned wait twice would have no gap
				// below twice its wait. One is enough to show it does not, and a
				// slow host has to stretch all four, the last by 700 ms, to hide
				// it.
				single := false
				for i, wait := range middle {
					single = single || e.arrived(i+1).Sub(e.arrived(i)) < 2*wait
				}
				if !single {
					t.Fatal("every wait was doubled")
				}
				closed(t, p)
			})
			t.Run("a storm that outlasts the 30 s fails the call", func(t *testing.T) {
				e := throttleStorm(t, endless)
				p, budget, log, err := call(t, e)
				// A fifth throttled retry would wait 1.4 s, past the 1.5 s: the
				// call ends at its fourth, when the storm still lasts.
				if err == nil || !errors.Is(err, ErrModelUnavailable) || !strings.Contains(err.Error(), "model HTTP 429") || !strings.Contains(err.Error(), "(after 5 attempts)") ||
					strings.Contains(err.Error(), "gave up") {
					t.Fatal(err)
				}
				if got := log.outcomes(); got != strings.TrimSpace(strings.Repeat("throttled ", 5)) {
					t.Fatal(got)
				}
				waited(t, e, middle...)
				closed(t, p)
				nothingHeld(t, budget, 0)
			})
			t.Run("a 429 is none of the class's attempts", func(t *testing.T) {
				attempts := map[CallClass]int{Interactive: interactiveAttempts, Flush: backgroundAttempts}[class] // 4, 3
				// Two 429s, then 503s: all of the class's attempts are left for
				// them, so its last one answers after attempts−1 of them, and
				// attempts of them fail the call.
				for _, failures := range []int{attempts - 1, attempts} {
					e := newEndpoint(t, func(n int, w http.ResponseWriter) {
						switch {
						case n <= 2:
							w.WriteHeader(http.StatusTooManyRequests)
						case n <= 2+failures:
							w.WriteHeader(http.StatusServiceUnavailable)
						default:
							io.WriteString(w, deepseekReply)
						}
					})
					_, _, log, err := call(t, e)
					want := "throttled throttled " + strings.Repeat("retryable ", failures) + "ok"
					if failures == attempts {
						want = strings.TrimSuffix(want, " ok")
					}
					if (err == nil) != (failures < attempts) || log.outcomes() != want || e.requests() != 2+attempts {
						t.Fatal(failures, "503s:", err, log.outcomes(), e.requests())
					}
				}
			})
			t.Run("the caller's deadline", func(t *testing.T) {
				// The first retry would wait 52.5 minutes, past the deadline:
				// the call answers with the refusal, and does not wait for
				// either.
				e := throttleStorm(t, endless)
				p, budget := deepseekOn(t, e, ModelConfig{}, nil)
				patiently(p, 0.5)
				anHour(p)
				log := &attemptLog{}
				Models{Planner: p}.Observe(log)
				short, cancel := context.WithTimeout(ctx, 30*time.Minute)
				defer cancel()
				done := make(chan error, 1)
				go func() {
					_, _, err := p.Complete(short, "s", "p")
					done <- err
				}()
				if err := await(t, done); err == nil || !strings.Contains(err.Error(), "model HTTP 429") || strings.Contains(err.Error(), "gave up") ||
					e.requests() != 1 || log.outcomes() != "throttled" {
					t.Fatal(err, e.requests(), log.outcomes())
				}
				closed(t, p)
				nothingHeld(t, budget, 0)
			})
			t.Run("the caller gives up during a wait", func(t *testing.T) {
				e := throttleStorm(t, endless)
				p, budget := deepseekOn(t, e, ModelConfig{}, nil)
				patiently(p, 0.5)
				anHour(p)
				// The call draws its jitter as it plans the wait.
				waiting := make(chan struct{}, 1)
				p.random = func() float64 {
					waiting <- struct{}{}
					return 0.5
				}
				log := &attemptLog{}
				Models{Planner: p}.Observe(log)
				cut, cancel := context.WithCancel(ctx)
				defer cancel()
				done := make(chan error, 1)
				go func() {
					_, _, err := p.Complete(cut, "s", "p")
					done <- err
				}()
				await(t, waiting)
				cancel()
				// It ends without the wait's 52.5 minutes, with the caller's
				// error, and sends nothing more.
				if err := await(t, done); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "the caller gave up") ||
					e.requests() != 1 || log.outcomes() != "throttled" {
					t.Fatal(err, e.requests(), log.outcomes())
				}
				closed(t, p)
				nothingHeld(t, budget, 0)
			})
			t.Run("five throttled retries at most", func(t *testing.T) {
				e := throttleStorm(t, endless)
				p, _ := deepseekOn(t, e, ModelConfig{}, nil)
				patiently(p, 0.5)
				p.policies[class].throttleFloor, p.policies[class].maxThrottleWait = 8*ms, time.Hour
				log := &attemptLog{}
				Models{Planner: p}.Observe(log)
				if _, _, err := p.Complete(ctx, "s", "p"); err == nil || log.outcomes() != strings.TrimSpace(strings.Repeat("throttled ", 6)) {
					t.Fatal(err, log.outcomes())
				}
				waited(t, e, 7*ms, 14*ms, 28*ms, 56*ms, 112*ms)
				closed(t, p)
			})
		})
	}

	// A Retry-After of 0, an invalid one or one already past names no wait,
	// so the 429 is retried patiently: here past a class of one attempt.
	t.Run("a Retry-After that names no wait", func(t *testing.T) {
		for _, header := range []string{"0", "soon", time.Now().Add(-time.Minute).UTC().Format(http.TimeFormat)} {
			e := newEndpoint(t, func(n int, w http.ResponseWriter) {
				if n == 1 {
					w.Header().Set("Retry-After", header)
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				io.WriteString(w, deepseekReply)
			})
			p, _ := deepseekOn(t, e, ModelConfig{MaxAttempts: 1}, nil)
			patiently(p, 0.5)
			log := &attemptLog{}
			Models{Planner: p}.Observe(log)
			if _, _, err := p.Complete(context.Background(), "s", "p"); err != nil || e.requests() != 2 || log.outcomes() != "throttled ok" {
				t.Fatal(header, err, e.requests(), log.outcomes())
			}
		}
	})
	// With a Retry-After the 429 is waited as before, as one of the class's
	// attempts: two with maxAttempts 2.
	t.Run("Retry-After", func(t *testing.T) {
		e := newEndpoint(t, func(_ int, w http.ResponseWriter) {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
		})
		p, _ := deepseekOn(t, e, ModelConfig{MaxAttempts: 2}, nil)
		patiently(p, 0.5)
		if _, _, err := p.Complete(context.Background(), "s", "p"); err == nil || e.requests() != 2 {
			t.Fatal(err, e.requests())
		}
		if gap := e.arrived(1).Sub(e.arrived(0)); gap < time.Second {
			t.Fatal("retried before its Retry-After", gap)
		}
	})
	// A Background call's 429s are its attempts, three, as before.
	t.Run("Background", func(t *testing.T) {
		e := throttleStorm(t, endless)
		p, _ := deepseekOn(t, e, ModelConfig{}, nil)
		patiently(p, 0.5)
		log := &attemptLog{}
		Models{Consolidator: p}.Observe(log)
		if _, _, err := p.Complete(WithCallClass(context.Background(), Background), "s", "p"); err == nil || e.requests() != 3 || log.outcomes() != "throttled throttled throttled" {
			t.Fatal(err, e.requests(), log.outcomes())
		}
		closed(t, p)
	})
}

// panicOnClose is a reply body whose Close panics.
type panicOnClose struct{ io.Reader }

func (panicOnClose) Close() error { panic("the body broke") }

// R63 on the panic path: a panic in a request's exchange fails its attempt,
// and the process goes on. A reservation the request left unresolved is
// settled at its input estimate; one it had settled is not settled again;
// and when the settlement panics too, the error says the reservation may
// still be held. Either way the flight gives its bulkhead permit back and
// ends, so Close does not wait for it.
func TestPanicPathSettles(t *testing.T) {
	// provider is a DeepSeek provider of one attempt a call whose requests
	// go to roundTrip instead of the network.
	provider := func(t *testing.T, roundTrip func(p *Provider, r *http.Request) (*http.Response, error)) (*Provider, *Budget, *attemptLog) {
		t.Helper()
		e := newEndpoint(t, func(int, http.ResponseWriter) { t.Error("a request reached the endpoint") })
		p, budget := deepseekOn(t, e, ModelConfig{MaxAttempts: 1}, nil)
		p.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) { return roundTrip(p, r) })
		log := &attemptLog{}
		Models{Planner: p}.Observe(log)
		return p, budget, log
	}
	ended := func(t *testing.T, p *Provider) {
		t.Helper()
		if free := freePermits(p.policies[Interactive].calls); free != interactiveCalls {
			t.Fatal("permits", free)
		}
		closed := make(chan struct{})
		go func() {
			p.Close()
			close(closed)
		}()
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("Close waits for the flight")
		}
	}

	t.Run("before the reservation is resolved", func(t *testing.T) {
		var sent atomic.Int64
		p, budget, log := provider(t, func(_ *Provider, r *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			sent.Store(int64(len(body)))
			panic("the transport broke")
		})
		_, _, err := p.Complete(context.Background(), "s", "p")
		if err == nil || !strings.Contains(err.Error(), "panic: the transport broke") || !strings.Contains(err.Error(), "; reservation settled at its input estimate") ||
			strings.Contains(err.Error(), "remains held") || log.outcomes() != "failed" {
			t.Fatal(err, log.outcomes())
		}
		ended(t, p)
		held, spent := accountHeld(t, budget, "deepseek")
		if attempts := budgetAttempts(t, budget); !near(held, 0) || sent.Load() == 0 || !near(spent, float64(sent.Load())*2/1e6) ||
			len(attempts) != 1 || attempts[0].actual == nil || !near(*attempts[0].actual, spent) {
			t.Fatal("held", held, "spent", spent, "for", sent.Load(), "bytes;", attempts)
		}
	})
	t.Run("after the reservation is settled", func(t *testing.T) {
		// The reply arrives and is settled at its metering; then closing its
		// body panics.
		p, budget, log := provider(t, func(_ *Provider, r *http.Request) (*http.Response, error) {
			io.Copy(io.Discard, r.Body)
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: panicOnClose{strings.NewReader(deepseekReply)}}, nil
		})
		_, _, err := p.Complete(context.Background(), "s", "p")
		if err == nil || !strings.Contains(err.Error(), "panic: the body broke") || strings.Contains(err.Error(), "reservation") || log.outcomes() != "failed" {
			t.Fatal(err, log.outcomes())
		}
		ended(t, p)
		held, spent := accountHeld(t, budget, "deepseek")
		if attempts := budgetAttempts(t, budget); !near(held, 0) || !near(spent, deepseekReplyCNY) || len(attempts) != 1 || attempts[0].actual == nil || !near(*attempts[0].actual, spent) {
			t.Fatal("held", held, "spent", spent, attempts)
		}
	})
	t.Run("when the settlement panics too", func(t *testing.T) {
		p, budget, _ := provider(t, func(p *Provider, r *http.Request) (*http.Response, error) {
			io.Copy(io.Discard, r.Body)
			// Without its budget the provider's settlement panics as well:
			// nothing can record the request then.
			p.budget = nil
			panic("the transport broke")
		})
		_, _, err := p.Complete(context.Background(), "s", "p")
		if err == nil || !strings.Contains(err.Error(), "panic: the transport broke") || !strings.Contains(err.Error(), "; any reservation remains held") ||
			strings.Contains(err.Error(), "input estimate") {
			t.Fatal(err)
		}
		ended(t, p)
		if held, spent := accountHeld(t, budget, "deepseek"); !near(held, reservations["deepseek"]) || spent != 0 {
			t.Fatal("held", held, "spent", spent)
		}
	})
}
