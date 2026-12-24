package controls

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"gitlab.com/phpboyscout/go/errors"
)

const (
	defaultInitialBackoff = 1 * time.Second
	defaultMaxBackoff     = 30 * time.Second
	defaultHealthInterval = 10 * time.Second
	backoffMultiplier     = 2.0

	// DefaultRestartResetInterval is the duration a service must run healthily
	// before its consecutive-failure restart counter resets to zero.
	DefaultRestartResetInterval = 30 * time.Second
)

// ErrRestartsExhausted is in the error a service or a child leaves behind when
// it has used up its restart policy: on ServiceInfo.Error, Errors() and the
// terminal ServiceEvent for a service, on Failure.Err for a child. Test for it
// with errors.Is; the service's last error is reachable the same way beside it.
//
// Nothing is stopped on its account (spec 0006 D4) unless WithStopOnGiveUp is
// set, or the service was declared WithRunToCompletion.
var ErrRestartsExhausted = errors.NewSentinel("controls.restarts_exhausted", "max restarts exceeded")

// runOutcome classifies the result of a single service run for the supervisor.
type runOutcome int

const (
	// outcomeCleanStart means Start returned nil — the service either completed
	// cleanly or, more commonly, serves in a background goroutine. It is NOT an
	// exit and is never restarted; such services are supervised via health checks.
	// For a WithRunToCompletion service it is completion (spec 0010 D6).
	outcomeCleanStart runOutcome = iota
	// outcomeCancelled means the run ended because the controller context was
	// cancelled (graceful shutdown). It never triggers a restart.
	outcomeCancelled
	// outcomeError means Start returned a non-nil, non-valid error while the
	// context was still live. Only this outcome may trigger a restart.
	outcomeError
)

// noopStop is the default StopFunc used when a service registers none.
func noopStop(context.Context) {}

// noopStart is the default StartFunc used when a service registers none.
func noopStart(context.Context) error { return nil }

// Services manages the collection of registered services and their lifecycle.
type Services struct {
	mu       sync.Mutex
	services []Service
	info     sync.Map // map[string]ServiceInfo
	// infoMu serialises every change to an info entry. Reads stay lock-free
	// through the sync.Map; it is the load-change-store of a writer that has
	// to be one step, because the supervisor recording how a run ended and the
	// stop goroutine recording how the stop ended run at the same moment
	// during shutdown, and whichever stored last used to win with a stale
	// copy (issue 13).
	infoMu     sync.Mutex
	validError ValidErrorFunc
	// probePanicsAsFailures counts a polled Status panic as one failure rather
	// than a breach (spec 0009 D10). Set by the controller at Start.
	probePanicsAsFailures bool
	// reporterFor makes the panic reporter for a registration index and site.
	// Wired at construction, nil without WithOnPanic (spec 0009 D11).
	reporterFor func(reporter any, name string, site PanicSite) panicReporter
	// stopOnGiveUp, deathWatch and completeOnAll are spec 0010's policy, and
	// endFor its one way to stop the controller. Set by the controller at Start.
	stopOnGiveUp  bool
	deathWatch    deathWatch
	completeOnAll bool
	endFor        func(cause StopCause, err error, service string)
	// outstanding counts declared services yet to complete, for CompleteOnAll.
	outstanding atomic.Int32
	// onUnableToStart is called when a service has failed without ever starting
	// cleanly and has exhausted its restart policy, so it will never start. Set
	// by the controller at Start, alongside validError.
	onUnableToStart func(name string, err error)
	// publish logs a failure and queues it for every consumer (spec 0008 D7).
	// Set by the controller at Start. index is the registration index.
	publish func(index int, ev ServiceEvent)
	// exits pairs each launched supervisor goroutine with the channel closed
	// when it returns, so the shutdown sequence can bound its wait for
	// supervisor exit and name any service whose StartFunc never returned (D10).
	exits []supervisorExit
}

// supervisorExit records the exit channel for a single supervisor goroutine.
// The channel is closed when the goroutine returns.
type supervisorExit struct {
	name   string
	exited chan struct{}
}

func (q *Services) add(s Service) {
	q.mu.Lock()
	defer q.mu.Unlock()

	// D5: default missing lifecycle funcs to no-ops so the supervisor and the
	// shutdown sequence never dereference a nil func.
	if s.Start == nil {
		s.Start = noopStart
	}

	if s.Stop == nil {
		s.Stop = noopStop
	}

	q.services = append(q.services, s)
	q.info.Store(s.Name, ServiceInfo{Name: s.Name})
}

// classifyRun determines the outcome of a single Start invocation. The validError
// predicate (if set) exempts expected terminal errors (e.g. http.ErrServerClosed)
// from being treated as failures.
func (q *Services) classifyRun(ctx context.Context, err error) runOutcome {
	return classifyOutcome(ctx, err, q.validError)
}

// classifyOutcome is the rule itself, with no receiver, so a Supervisor's
// children read it rather than reimplementing it. Note the second clause: a
// returned context.Canceled counts as a cancellation even when ctx is still
// live, because a unit that reports itself cancelled is not failing.
func classifyOutcome(ctx context.Context, err error, valid ValidErrorFunc) runOutcome {
	if err == nil {
		return outcomeCleanStart
	}

	if ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return outcomeCancelled
	}

	// A panic is a defect, so no ValidErrorFunc may pass it as an expected
	// finish (spec 0009 D5).
	if errors.Is(err, ErrPanicked) {
		return outcomeError
	}

	if valid != nil && valid(err) {
		return outcomeCancelled
	}

	return outcomeError
}

// restartsExhausted reports whether a unit has used up its restart allowance.
//
// MaxRestarts <= 0 means UNLIMITED, not none. Writing it the other way round is
// precisely the divergence sharing RestartPolicy exists to prevent, and the
// first draft of the supervisor's loop had it. One copy, two callers.
func restartsExhausted(policy *RestartPolicy, restarts int) bool {
	return policy.MaxRestarts > 0 && restarts >= policy.MaxRestarts
}

// monitorHealth supervises a background-serving service via its Status probe. It
// returns true, with the health error, if it ended because the health-failure
// threshold was breached (a restart-worthy condition), or false if it ended
// because the context was cancelled or there is nothing to monitor (in which case
// the service is supervised purely by its clean start and should simply wait for
// shutdown).
func (q *Services) monitorHealth(ctx context.Context, index int, srv Service,
	updateInfo func(func(*ServiceInfo)),
) (bool, error) {
	if srv.RestartPolicy.HealthFailureThreshold <= 0 || srv.Status == nil {
		// Nothing to monitor: a clean start is not an exit, so block until the
		// controller shuts down rather than falling through to a restart.
		<-ctx.Done()

		return false, nil
	}

	healthInterval := positiveOr(srv.RestartPolicy.HealthCheckInterval, defaultHealthInterval)

	healthFailures := 0

	for {
		select {
		case <-time.After(healthInterval):
			if err := callProbe(srv.Status, q.reporter(index, srv.Name, SiteProbe)); err != nil {
				healthFailures++
				if healthFailures >= srv.RestartPolicy.HealthFailureThreshold || q.breachesAtOnce(err) {
					return true, q.breach(ctx, index, srv, err, updateInfo)
				}
			} else {
				healthFailures = 0 // Reset on success
			}
		case <-ctx.Done():
			return false, nil
		}
	}
}

// breach stops a service whose Status breached and records why.
func (q *Services) breach(ctx context.Context, index int, srv Service, err error,
	updateInfo func(func(*ServiceInfo)),
) error {
	stopErr := callStop(ctx, srv, q.reporter(index, srv.Name, SiteStop))
	healthErr := errors.Wrap(err, "health check failed")

	updateInfo(func(i *ServiceInfo) {
		i.Error = healthErr
		// Once shutdown has begun only the shutdown writes StopErr (spec 0008
		// D4); checked under infoMu, which orders it against that write.
		if ctx.Err() == nil {
			i.StopErr = stopErr
		}
	})

	return healthErr
}

// breachesAtOnce reports whether a polled Status error ends the run whatever
// the count: a panic is a defect, not a reading (spec 0009 D9).
func (q *Services) breachesAtOnce(err error) bool {
	return !q.probePanicsAsFailures && errors.Is(err, ErrPanicked)
}

// reporter reports a registered service's panics at site, or is nil.
func (q *Services) reporter(index int, name string, site PanicSite) panicReporter {
	if q.reporterFor == nil {
		return nil
	}

	return q.reporterFor(index, name, site)
}

func (q *Services) start(ctx context.Context, wg *sync.WaitGroup) {
	q.mu.Lock()
	defer q.mu.Unlock()

	// Counted before any supervisor runs, so an immediate completion cannot
	// see zero (spec 0010 D10).
	var declared int32

	for _, s := range q.services {
		if s.runToCompletion {
			declared++
		}
	}

	q.outstanding.Store(declared)

	for index, s := range q.services {
		exited := make(chan struct{})
		q.exits = append(q.exits, supervisorExit{name: s.Name, exited: exited})

		go func() {
			defer close(exited)

			q.supervise(ctx, index, s, wg)
		}()
	}
}

// awaitSupervisors blocks until every supervisor goroutine has exited or ctx is
// done, whichever comes first. It returns the names of services whose
// supervisors had not exited by the deadline — i.e. whose StartFuncs ignored
// cancellation. The stuck goroutines are abandoned rather than force-drained:
// decrementing the wait group on their behalf would race a late-returning
// Start into a double-decrement panic (D10).
func (q *Services) awaitSupervisors(ctx context.Context) []string {
	q.mu.Lock()
	exits := make([]supervisorExit, len(q.exits))
	copy(exits, q.exits)
	q.mu.Unlock()

	var stuck []string

	for _, e := range exits {
		select {
		case <-e.exited:
		case <-ctx.Done():
			// Deadline reached (or already elapsed when we got here). A final
			// non-blocking check distinguishes "exited at the same instant"
			// from genuinely stuck, so a service is never reported abandoned
			// after its supervisor actually returned.
			select {
			case <-e.exited:
			default:
				stuck = append(stuck, e.name)
			}
		}
	}

	return stuck
}

func (q *Services) supervise(ctx context.Context, index int, srv Service, wg *sync.WaitGroup) {
	started := false

	markStarted := func() {
		if !started {
			wg.Done()

			started = true
		}
	}
	defer markStarted() // ensure wg is decremented if we exit early

	// Deliberately NOT the `started` flag above: that one is a wg.Done guard and
	// is fired by the defer on every exit, including a failing one. This records
	// whether the service ever actually started cleanly, which is half of what
	// UnableToStart requires (D4).
	cleanStart := false

	updateInfo := func(update func(*ServiceInfo)) { q.mutateInfo(srv.Name, update) }

	if srv.RestartPolicy == nil {
		if q.runOnce(ctx, index, srv, updateInfo) {
			markStarted()
			q.watchForDeath(ctx, index, srv, updateInfo)
		}

		return
	}

	q.runWithRestartPolicy(ctx, index, srv, markStarted, &cleanStart, updateInfo)
}

// callStart runs a service's start, converting a panic into the run's error.
// The error is built inside the deferred call, so its stack is the panic's.
func (q *Services) callStart(ctx context.Context, index int, srv Service) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.Newf("controls: service %q %w: %v", srv.Name, ErrPanicked, r)
			q.reporter(index, srv.Name, SiteStart).report(r, err)
		}
	}()

	return srv.Start(ctx)
}

// runOnce runs a service with no restart policy, and reports whether it
// started cleanly in the background.
func (q *Services) runOnce(ctx context.Context, index int, srv Service, updateInfo func(func(*ServiceInfo))) bool {
	updateInfo(func(i *ServiceInfo) { i.LastStarted = time.Now() })

	err := q.callStart(ctx, index, srv)

	updateInfo(func(i *ServiceInfo) {
		i.LastStopped = time.Now()
		i.Error = err
	})

	// Only forward genuine errors; a clean start, a cancellation, or a valid
	// terminal error (e.g. http.ErrServerClosed) is not a failure.
	switch q.outcomeOf(ctx, srv, err) {
	case outcomeCleanStart:
		if srv.runToCompletion {
			q.complete(srv)

			return false
		}

		return true
	case outcomeCancelled:
		return false
	case outcomeError:
		// A service with no restart policy has no retries, so its first genuine
		// error is already exhaustion, and it never started cleanly (that would
		// have classified as outcomeCleanStart). Both halves of D4 hold here on
		// the first failure, which is easy to miss when the restart loop is the
		// code being reasoned about.
		if q.onUnableToStart != nil {
			q.onUnableToStart(srv.Name, err)
		}

		q.terminal(index, srv, ServiceEvent{Service: srv.Name, Kind: EventUnableToStart, Err: err})
	}

	return false
}

// outcomeOf classifies a run, by completionOutcome for a declared service.
func (q *Services) outcomeOf(ctx context.Context, srv Service, err error) runOutcome {
	if srv.runToCompletion {
		return completionOutcome(ctx, err)
	}

	return q.classifyRun(ctx, err)
}

// completionOutcome classifies a declared service's run: only nil with the
// context live is completion, and every other return then is a failure, a
// cancellation and a valid error included (spec 0010 D6).
func completionOutcome(ctx context.Context, err error) runOutcome {
	switch {
	case ctx.Err() != nil:
		return outcomeCancelled
	case err == nil:
		return outcomeCleanStart
	default:
		return outcomeError
	}
}

// terminal publishes a terminal failure and then, under the give-up policy,
// stops the controller. Every terminal path goes through it (spec 0010 D11),
// and publishing first admits the event before shutdown's cutoff (D2).
func (q *Services) terminal(index int, srv Service, ev ServiceEvent) {
	q.publish(index, ev)

	if q.stopOnGiveUp || srv.runToCompletion {
		q.endFor(CauseGaveUp, ev.Err, srv.Name)
	}
}

// complete stops the controller for a declared service's completion, or under
// CompleteOnAll for the last one outstanding.
func (q *Services) complete(srv Service) {
	if q.completeOnAll && q.outstanding.Add(-1) > 0 {
		return
	}

	q.endFor(CauseCompleted, nil, srv.Name)
}

// watchForDeath polls the Status of a no-policy service that started cleanly,
// under WithStopOnGiveUp, and gives it up after the threshold. It never stops
// the service: nothing restarts it, and shutdown follows (spec 0010 D4).
func (q *Services) watchForDeath(ctx context.Context, index int, srv Service, updateInfo func(func(*ServiceInfo))) {
	if !q.stopOnGiveUp || srv.Status == nil {
		return
	}

	failures := 0

	for {
		select {
		case <-time.After(q.deathWatch.interval):
		case <-ctx.Done():
			return
		}

		err := callProbe(srv.Status, q.reporter(index, srv.Name, SiteProbe))
		if err == nil {
			failures = 0

			continue
		}

		failures++
		if failures < q.deathWatch.threshold && !q.breachesAtOnce(err) {
			continue
		}

		// A death noticed after the cancel is shutdown (spec 0008 D6).
		if ctx.Err() != nil {
			return
		}

		healthErr := errors.Wrap(err, "health check failed")

		updateInfo(func(i *ServiceInfo) { i.Error = healthErr })
		q.terminal(index, srv, ServiceEvent{Service: srv.Name, Kind: EventFailed, Err: healthErr})

		return
	}
}

// reportExhausted records and forwards the terminal failure of a service that
// has run out of restarts.
//
// cleanStart is whether it ever started cleanly. Never having done so, having
// now exhausted its policy, is what UnableToStart means (0003 D4): the service
// will never start. A service that DID start cleanly and failed later is an
// ordinary failure, however many restarts it then used up.
func (q *Services) reportExhausted(index int, srv Service, err error, cleanStart bool, restarts int,
	updateInfo func(func(*ServiceInfo)),
) {
	finalErr := exhaustedWith(ErrRestartsExhausted.Error(), err)

	updateInfo(func(i *ServiceInfo) { i.Error = finalErr })

	kind := EventFailed

	if !cleanStart {
		kind = EventUnableToStart

		if q.onUnableToStart != nil {
			q.onUnableToStart(srv.Name, finalErr)
		}
	}

	q.terminal(index, srv, ServiceEvent{Service: srv.Name, Kind: kind, Err: finalErr, Restarts: restarts})
}

// exhausted is the terminal error of a unit that used up its restart policy.
// It unwraps to ErrRestartsExhausted and to the cause, so errors.Is matches
// either, and it prints exactly what errors.Wrap printed before it existed, so
// nothing matching the message notices (spec 0006 D2).
type exhausted struct {
	msg   string
	cause error
}

func (e *exhausted) Error() string   { return e.msg + ": " + e.cause.Error() }
func (e *exhausted) Unwrap() []error { return []error{ErrRestartsExhausted, e.cause} }

// exhaustedWith builds the terminal error for a cause, or is the sentinel
// alone when there is none.
func exhaustedWith(msg string, cause error) error {
	if cause == nil {
		return ErrRestartsExhausted
	}

	return &exhausted{msg: msg, cause: cause}
}

func calculateNextBackoff(current, max time.Duration) time.Duration {
	next := time.Duration(float64(current) * backoffMultiplier)
	if next > max || next < 0 {
		return max
	}

	return next
}

// restartTimings holds the resolved backoff/reset parameters for a restart loop.
type restartTimings struct {
	backoff       time.Duration
	maxBackoff    time.Duration
	resetInterval time.Duration
}

// initialBackoff resolves the starting backoff for a policy, applying the default
// when unset. Shared by the initial timings and the post-healthy-run reset.
func initialBackoff(p *RestartPolicy) time.Duration {
	return positiveOr(p.InitialBackoff, defaultInitialBackoff)
}

// positiveOr is d, or fallback when d is not positive: a negative wait returns
// at once, which would turn the loop it paces into a busy one.
func positiveOr(d, fallback time.Duration) time.Duration {
	if d <= 0 {
		return fallback
	}

	return d
}

func resolveRestartTimings(p *RestartPolicy) restartTimings {
	return restartTimings{
		backoff:       initialBackoff(p),
		maxBackoff:    positiveOr(p.MaxBackoff, defaultMaxBackoff),
		resetInterval: positiveOr(p.RestartResetInterval, DefaultRestartResetInterval),
	}
}

// runOnceWithRestart performs a single supervised run. It returns the Start error,
// the health error of a breach (kept apart because the Start error feeds
// exhaustedWith, spec 0006 D2), and whether the restart loop should keep going
// (false means terminate: graceful shutdown or a clean start with no exit).
func (q *Services) runOnceWithRestart(ctx context.Context, index int, srv Service, markStarted func(),
	cleanStart *bool, updateInfo func(func(*ServiceInfo)),
) (error, error, bool) {
	updateInfo(func(i *ServiceInfo) { i.LastStarted = time.Now() })

	err := q.callStart(ctx, index, srv)

	updateInfo(func(i *ServiceInfo) {
		i.LastStopped = time.Now()
		i.Error = err
	})

	switch q.outcomeOf(ctx, srv, err) {
	case outcomeCancelled:
		// Graceful shutdown (or an expected terminal error). Never restart.
		return err, nil, false
	case outcomeCleanStart:
		// Finished work has nothing left to monitor.
		if srv.runToCompletion {
			q.complete(srv)

			return err, nil, false
		}

		// Start returned nil: the service serves in the background. Mark it
		// started and supervise it via its health check. monitorHealth blocks
		// until the context is cancelled (shutdown) or the health threshold is
		// breached. A clean start that is not health-failed is never an exit.
		markStarted()

		*cleanStart = true

		breached, healthErr := q.monitorHealth(ctx, index, srv, updateInfo)

		// A breach noticed after the cancel is shutdown, not a failure (spec 0008
		// D6): monitorHealth may have been inside Status when it came.
		if breached && ctx.Err() != nil {
			return err, nil, false
		}

		return err, healthErr, breached
	default: // outcomeError
		return err, nil, true
	}
}

func (q *Services) runWithRestartPolicy(ctx context.Context, index int, srv Service, markStarted func(), cleanStart *bool,
	updateInfo func(func(*ServiceInfo)),
) {
	restarts := 0
	timings := resolveRestartTimings(srv.RestartPolicy)

	for {
		runStarted := time.Now()

		err, healthErr, keepGoing := q.runOnceWithRestart(ctx, index, srv, markStarted, cleanStart, updateInfo)
		if !keepGoing {
			return
		}

		// The run ended in a failure (Start error or health breach). If it ran
		// healthily for long enough, reset both the consecutive-failure counter
		// and the backoff (F6a) — otherwise a service healthy for hours still
		// waits the accumulated MaxBackoff before its next restart.
		if time.Since(runStarted) >= timings.resetInterval {
			restarts = 0
			timings.backoff = initialBackoff(srv.RestartPolicy)
		}

		// Check if we've exhausted restarts.
		if restartsExhausted(srv.RestartPolicy, restarts) {
			// The health error too, so a breach's cause, a probe panic's
			// included, reaches the terminal event (spec 0009 D12).
			q.reportExhausted(index, srv, cmp.Or(err, healthErr), *cleanStart, restarts, updateInfo)

			return
		}

		restarts++

		updateInfo(func(i *ServiceInfo) { i.RestartCount = restarts })

		q.publish(index, ServiceEvent{Service: srv.Name, Kind: EventRetrying, Err: cmp.Or(err, healthErr), Restarts: restarts})

		// Wait for backoff or cancellation.
		select {
		case <-time.After(timings.backoff):
			timings.backoff = calculateNextBackoff(timings.backoff, timings.maxBackoff)

			continue
		case <-ctx.Done():
			return
		}
	}
}

// recordStopErr stores how a stop ended, for a service the caller may no longer
// be holding.
func (q *Services) recordStopErr(name string, stopErr error) {
	q.mutateInfo(name, func(i *ServiceInfo) { i.StopErr = stopErr })
}

// mutateInfo applies update to the named service's ServiceInfo as one step,
// so two writers cannot lose each other's fields. update must not block: the
// lock is held across it and every other writer waits.
func (q *Services) mutateInfo(name string, update func(*ServiceInfo)) {
	q.infoMu.Lock()
	defer q.infoMu.Unlock()

	if v, ok := q.info.Load(name); ok {
		info, _ := v.(ServiceInfo)
		update(&info)
		q.info.Store(name, info)
	}
}

// stop shuts services down in reverse registration order, one at a time. Each
// StopFunc runs in its own goroutine and is awaited against ctx.Done(): a
// context-ignoring stop is abandoned at the shutdown deadline rather than hanging
// the caller (and Wait()) forever. The abandoned goroutine is left to finish on
// its own. It returns the steps that did not finish cleanly, in the order
// reached (spec 0008 D4).
//
// The lock is released for the whole stop sequence (D12): holding q.mu while
// awaiting each StopFunc would hang every health probe exactly when a load
// balancer most needs a prompt not-ready answer.
func (q *Services) stop(ctx context.Context) []Unfinished {
	services := q.snapshot()

	var unfinished []Unfinished

	for i := len(services) - 1; i >= 0; i-- {
		if u, ok := q.stopOne(ctx, services[i], q.reporter(i, services[i].Name, SiteStop)); !ok {
			unfinished = append(unfinished, u)
		}
	}

	return unfinished
}

// stopOne runs one shutdown step. The step is settled once, by whichever of the
// stop's result and the abandonment reaches it first; the other is discarded,
// so a stop returning after it was abandoned cannot overwrite the record.
func (q *Services) stopOne(ctx context.Context, s Service, report panicReporter) (Unfinished, bool) {
	// Decided before launching, so this stop's result never competes for the
	// record: without it, an instant stop after a slow one races an
	// already-closed ctx.Done() and is reported abandoned at random.
	if ctx.Err() != nil {
		q.recordStopErr(s.Name, ErrStopAbandoned)

		go func() { _ = callStop(ctx, s, report) }()

		return Unfinished{Service: s.Name, Reason: StopUnbudgeted}, false
	}

	var settled atomic.Bool

	var stopErr error

	done := make(chan struct{})

	go func() {
		defer close(done)

		err := callStop(ctx, s, report)
		if settled.CompareAndSwap(false, true) {
			stopErr = err
			q.recordStopErr(s.Name, err)
		}
	}()

	select {
	case <-done:
	case <-ctx.Done():
		if settled.CompareAndSwap(false, true) {
			q.recordStopErr(s.Name, ErrStopAbandoned)

			return Unfinished{Service: s.Name, Reason: StopAbandoned}, false
		}

		// The stop settled first and closes done straight after.
		<-done
	}

	if stopErr != nil {
		return Unfinished{Service: s.Name, Reason: StopFailed, Err: stopErr}, false
	}

	return Unfinished{}, true
}

// callStop stops a service and reports how it ended. Stop is never nil
// (defaulted at registration).
//
// A panic is contained and converted rather than swallowed. It used to be
// swallowed here and not contained at all on the health-restart path, which
// called Stop directly — so the same defect either vanished or killed the
// process depending on which path reached it.
func callStop(ctx context.Context, s Service, report panicReporter) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.Newf("controls: stopping %q %w: %v", s.Name, ErrPanicked, r)
			report.report(r, err)
		}
	}()

	// Both set is a mistake rather than something to merge: calling a service's
	// stop twice is worse than ignoring the half that cannot report.
	if s.StopErr != nil {
		return s.StopErr(ctx)
	}

	return callStopFunc(ctx, s.Stop, report)
}

// callStopFunc runs a plain StopFunc, which cannot report anything, and
// contains a panic in it.
//
// It exists because a Supervisor's Child carries a bare StopFunc: a child is
// not a Service and giving it one to satisfy this signature would be the tail
// wagging the dog.
func callStopFunc(ctx context.Context, fn StopFunc, report panicReporter) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.Newf("controls: stop %w: %v", ErrPanicked, r)
			report.report(r, err)
		}
	}()

	if fn != nil {
		fn(ctx)
	}

	return nil
}

// callProbe calls fn and returns any error it produces. If fn panics, the panic
// value is converted to an error so that a misbehaving StatusFunc or ProbeFunc
// cannot crash the server.
func callProbe(fn func() error, report panicReporter) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.Newf("probe %w: %v", ErrPanicked, r)
			report.report(r, err)
		}
	}()

	return fn()
}

// snapshot copies the registered services, so a probe is never called under
// q.mu: a probe that blocks would otherwise hold up stop and awaitSupervisors,
// which take it before any deadline applies (spec 0008 D10).
func (q *Services) snapshot() []Service {
	q.mu.Lock()
	defer q.mu.Unlock()

	return slices.Clone(q.services)
}

func (q *Services) status() HealthReport {
	services := q.snapshot()

	report := HealthReport{
		OverallHealthy: true,
		Services:       make([]ServiceStatus, 0, len(services)),
	}

	for i, s := range services {
		status := ServiceStatus{
			Name:   s.Name,
			Status: "OK",
		}

		if s.Status != nil {
			if err := callProbe(s.Status, q.reporter(i, s.Name, SiteProbe)); err != nil {
				status.Status = "ERROR"
				status.Error = err.Error()
				report.OverallHealthy = false
			}
		}

		report.Services = append(report.Services, status)
	}

	return report
}

func (q *Services) liveness() HealthReport {
	services := q.snapshot()

	report := HealthReport{
		OverallHealthy: true,
		Services:       make([]ServiceStatus, 0, len(services)),
	}

	for i, s := range services {
		status := ServiceStatus{
			Name:   s.Name,
			Status: "OK",
		}

		probed := q.reporter(i, s.Name, SiteProbe)

		var err error
		if s.Liveness != nil {
			err = callProbe(s.Liveness, probed)
		} else if s.Status != nil {
			err = callProbe(s.Status, probed)
		}

		if err != nil {
			status.Status = "ERROR"
			status.Error = err.Error()
			report.OverallHealthy = false
		}

		report.Services = append(report.Services, status)
	}

	return report
}

func (q *Services) readiness() HealthReport {
	services := q.snapshot()

	report := HealthReport{
		OverallHealthy: true,
		Services:       make([]ServiceStatus, 0, len(services)),
	}

	for i, s := range services {
		status := ServiceStatus{
			Name:   s.Name,
			Status: "OK",
		}

		probed := q.reporter(i, s.Name, SiteProbe)

		var err error
		if s.Readiness != nil {
			err = callProbe(s.Readiness, probed)
		} else if s.Status != nil {
			err = callProbe(s.Status, probed)
		}

		if err != nil {
			status.Status = "ERROR"
			status.Error = err.Error()
			report.OverallHealthy = false
		}

		report.Services = append(report.Services, status)
	}

	return report
}

// Service represents a managed background service with start/stop lifecycle,
// health probes, and optional restart policy.
type Service struct {
	Name          string
	Start         StartFunc
	Stop          StopFunc
	StopErr       StopErrFunc
	Status        StatusFunc
	Liveness      ProbeFunc
	Readiness     ProbeFunc
	RestartPolicy *RestartPolicy

	runToCompletion bool
}
