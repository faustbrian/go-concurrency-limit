// Package resilience_test is a non-releasable composition harness for published
// adaptive admission, Retry and Hedge contracts. Each physical attempt owns its
// admission; local refusal/drop/ignored outcomes must not pollute dependency
// learning. It models caller-owned ordering and budgets, not real services,
// production adapter code or cancellation of uncooperative work. Run from this
// module with workspace resolution disabled; it does not add dependencies/cgo
// to the public root package.
package resilience_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	concurrencylimit "github.com/faustbrian/go-concurrency-limit"
	"github.com/faustbrian/go-hedge"
	"github.com/faustbrian/go-resilience/v2"
	"github.com/faustbrian/go-retry/v2"
)

func TestRetryAndHedgeConsumeOneSharedAmplificationBudget(t *testing.T) {
	t.Parallel()

	budget, err := resilience.NewBudget(resilience.BudgetConfig{
		MaxResources:              1,
		MaxScopes:                 1,
		MaxAdditionalPerExecution: 3,
		MaxConcurrentAdditional:   3,
		MaxAdditionalPerWindow:    3,
		AdditionalWindow:          time.Minute,
		PermitTTL:                 time.Minute,
		Clock:                     retry.SystemClock{},
	})
	if err != nil {
		t.Fatal(err)
	}
	metadata, err := resilience.NewMetadata("logical", "lookup", "dependency")
	if err != nil {
		t.Fatal(err)
	}
	scope, ctx, err := budget.Start(context.Background(), metadata)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scope.Close() })
	retryPolicy, err := retry.NewPolicyStrict(retry.Config{
		Backoff: retry.Constant(0), MaxAttempts: 2,
		Clock: retry.SystemClock{}, Sleeper: retry.SystemSleeper{},
		Classifier: retry.RetryableClassifier(), UseResilienceBudget: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	hedgePolicy, err := hedge.NewPolicy(hedge.Config[string]{
		MaxHedges: 2, ReplaySafe: true, Delay: time.Millisecond,
		TotalTimeout: time.Second, CleanupTimeout: time.Second,
		Clock: hedge.RealClock{}, UseResilienceBudget: true, Resource: "dependency",
		Classifier: hedge.ClassifyFunc[string](func(context.Context, hedge.AttemptResult[string]) (hedge.Classification, error) {
			return hedge.ClassificationFailure, nil
		}),
		Disposer:           hedge.DisposeFunc[string](func(context.Context, string) error { return nil }),
		FactoryFailureMode: hedge.FactoryFailureStop,
	})
	if err != nil {
		t.Fatal(err)
	}

	var invocations atomic.Uint64
	var physical atomic.Uint64
	firstHedgeStarted := make(chan struct{})
	var firstHedgeSignal sync.Once
	var secondReport hedge.Report
	var lineageMu sync.Mutex
	lineage := make(map[uint64]resilience.Attempt)
	var lineageErr error
	retryResult, executeErr := retry.DoStrict(ctx, retryPolicy, func(ctx context.Context) (retry.AttemptResult[string], error) {
		invocation := invocations.Add(1)
		value, report, hedgeErr := hedge.Do(ctx, hedgePolicy, hedge.AttemptFactoryFunc[string](func(info hedge.AttemptInfo) (hedge.Attempt[string], string, error) {
			return func(attemptCtx context.Context) (string, error) {
				physical.Add(1)
				attempt, attached := resilience.AttemptFromContext(attemptCtx)
				lineageMu.Lock()
				if _, duplicate := lineage[attempt.Ordinal]; !attached || duplicate {
					lineageErr = errors.New("missing or duplicate physical-attempt lineage")
				} else {
					lineage[attempt.Ordinal] = attempt
				}
				lineageMu.Unlock()
				if invocation == 1 && !info.Hedge {
					<-firstHedgeStarted
				}
				if invocation == 1 && info.Hedge {
					firstHedgeSignal.Do(func() { close(firstHedgeStarted) })
				}
				if invocation == 2 {
					time.Sleep(5 * time.Millisecond)
				}
				return "failed", errors.New("downstream")
			}, "dependency", nil
		}))
		if waitErr := report.Wait(context.WithoutCancel(ctx)); waitErr != nil {
			t.Fatalf("wait: %v", waitErr)
		}
		if invocation == 2 {
			secondReport = report
		}
		return retry.AttemptResult[string]{Value: value, Outcome: retry.OutcomeKnown}, retry.Retryable(hedgeErr)
	})
	var exhausted *retry.ExhaustedError
	if !errors.As(executeErr, &exhausted) || retryResult.Value != "" || retryResult.Outcome != retry.OutcomeKnown || retryResult.Retry.Attempts != 2 {
		t.Fatalf("retry result = %+v, error = %v", retryResult, executeErr)
	}
	if invocations.Load() != 2 || physical.Load() != 4 || secondReport.BudgetDenied != 2 || secondReport.HedgesStarted != 0 {
		t.Fatalf("invocations = %d, physical = %d, second report = %+v", invocations.Load(), physical.Load(), secondReport)
	}
	if snapshot := scope.Snapshot(); snapshot.AdditionalAdmitted != 3 || snapshot.AdditionalActive != 0 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if lineageErr != nil || len(lineage) != 4 {
		t.Fatalf("lineage count = %d, error = %v", len(lineage), lineageErr)
	}
	for ordinal, want := range map[uint64]struct {
		origin resilience.AttemptOrigin
		parent uint64
	}{
		1: {resilience.OriginOriginal, 0},
		2: {resilience.OriginHedge, 1},
		3: {resilience.OriginHedge, 1},
		4: {resilience.OriginRetry, 1},
	} {
		if attempt := lineage[ordinal]; attempt.Origin != want.origin || attempt.ParentOrdinal != want.parent {
			t.Fatalf("attempt %d = %+v, want origin %s parent %d", ordinal, attempt, want.origin, want.parent)
		}
	}
	if err := scope.Close(); err != nil || !scope.Snapshot().Closed {
		t.Fatalf("scope close = %v, snapshot = %+v", err, scope.Snapshot())
	}
}

func TestRetryAndHedgeBorrowAnOuterAttemptWithoutCompletingItsPermit(t *testing.T) {
	clock := retry.SystemClock{}
	budget, err := resilience.NewBudget(resilience.BudgetConfig{
		MaxResources: 1, MaxScopes: 1, MaxAdditionalPerExecution: 1,
		MaxConcurrentAdditional: 1, MaxAdditionalPerWindow: 1,
		AdditionalWindow: time.Minute, PermitTTL: time.Minute, Clock: clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	metadata, err := resilience.NewMetadata("borrowed", "lookup", "dependency")
	if err != nil {
		t.Fatal(err)
	}
	scope, ctx, err := budget.Start(context.Background(), metadata)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scope.Close() })
	_, original, originalPermit, err := resilience.AdmitAttempt(ctx, resilience.OriginOriginal, 0, clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := originalPermit.Complete(); err != nil {
		t.Fatal(err)
	}
	borrowedCtx, outer, outerPermit, err := resilience.AdmitAttempt(ctx, resilience.OriginRetry, original.Ordinal, clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = outerPermit.Complete() })
	retryPolicy, err := retry.NewPolicyStrict(retry.Config{
		Backoff: retry.Constant(0), MaxAttempts: 2, Clock: clock,
		Sleeper: retry.SystemSleeper{}, Classifier: retry.RetryableClassifier(), UseResilienceBudget: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	hedgePolicy, err := hedge.NewPolicy(hedge.Config[string]{
		MaxHedges: 1, ReplaySafe: true, Delay: time.Hour,
		TotalTimeout: time.Second, CleanupTimeout: time.Second,
		Clock: hedge.RealClock{}, UseResilienceBudget: true, Resource: "dependency",
		Classifier: hedge.ClassifyFunc[string](func(_ context.Context, result hedge.AttemptResult[string]) (hedge.Classification, error) {
			if result.Err == nil {
				return hedge.ClassificationSuccess, nil
			}
			return hedge.ClassificationFailure, nil
		}),
		Disposer:           hedge.DisposeFunc[string](func(context.Context, string) error { return nil }),
		FactoryFailureMode: hedge.FactoryFailureStop,
	})
	if err != nil {
		t.Fatal(err)
	}
	var report hedge.Report
	result, executeErr := retry.DoStrict(borrowedCtx, retryPolicy, func(ctx context.Context) (retry.AttemptResult[string], error) {
		attempt, ok := resilience.AttemptFromContext(ctx)
		if !ok || attempt != outer {
			return retry.AttemptResult[string]{Outcome: retry.OutcomeKnown}, errors.New("retry changed borrowed lineage")
		}
		value, innerReport, hedgeErr := hedge.Do(ctx, hedgePolicy, hedge.AttemptFactoryFunc[string](func(hedge.AttemptInfo) (hedge.Attempt[string], string, error) {
			return func(ctx context.Context) (string, error) {
				attempt, ok := resilience.AttemptFromContext(ctx)
				if !ok || attempt != outer {
					return "", errors.New("hedge changed borrowed lineage")
				}
				return "healthy", nil
			}, "dependency", nil
		}))
		report = innerReport
		return retry.AttemptResult[string]{Value: value, Outcome: retry.OutcomeKnown}, hedgeErr
	})
	if executeErr != nil || result.Value != "healthy" || result.Outcome != retry.OutcomeKnown || result.Retry.Attempts != 1 {
		t.Fatalf("borrowed execution = %+v, error = %v", result, executeErr)
	}
	if err := report.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if report.AttemptsStarted != 1 || report.HedgesStarted != 0 || report.BudgetDenied != 0 {
		t.Fatalf("borrowed hedge report = %+v", report)
	}
	if snapshot := scope.Snapshot(); snapshot.AdditionalAdmitted != 1 || snapshot.AdditionalActive != 1 {
		t.Fatalf("outer permit ownership changed: %+v", snapshot)
	}
	if err := outerPermit.Complete(); err != nil || scope.Snapshot().AdditionalActive != 0 {
		t.Fatalf("outer completion = %v, snapshot = %+v", err, scope.Snapshot())
	}
	if err := scope.Close(); err != nil || !scope.Snapshot().Closed {
		t.Fatalf("scope close = %v, snapshot = %+v", err, scope.Snapshot())
	}
}

func TestLocalAdmissionRejectionIsNotRetried(t *testing.T) {
	limiter := mustFixedLimiter(t)
	holder, err := limiter.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Complete(concurrencylimit.OutcomeIgnored) }()

	policy, err := retry.NewPolicyStrict(retry.Config{
		Backoff: retry.Constant(0), MaxAttempts: 3,
		Clock: retry.SystemClock{}, Sleeper: retry.SystemSleeper{},
		Classifier: retry.RetryableClassifier(),
	})
	if err != nil {
		t.Fatal(err)
	}
	var logicalAttempts atomic.Uint64
	var downstreamCalls atomic.Uint64
	result, err := retry.DoStrict(context.Background(), policy, func(ctx context.Context) (retry.AttemptResult[struct{}], error) {
		logicalAttempts.Add(1)
		value, executeErr := concurrencylimit.Execute(ctx, limiter, func(context.Context) (struct{}, error) {
			downstreamCalls.Add(1)
			return struct{}{}, errors.New("downstream failure")
		})
		return retry.AttemptResult[struct{}]{Value: value, Outcome: retry.OutcomeKnown}, executeErr
	})
	if !errors.Is(err, concurrencylimit.ErrLimitExceeded) {
		t.Fatalf("retry.DoStrict() error = %v, want ErrLimitExceeded", err)
	}
	if result.Outcome != retry.OutcomeKnown || result.Retry.Attempts != 1 || result.Retry.Reason != retry.ReasonPermanent || logicalAttempts.Load() != 1 {
		t.Fatalf("retry result = %+v, logical attempts = %d", result, logicalAttempts.Load())
	}
	if downstreamCalls.Load() != 0 {
		t.Fatalf("downstream calls = %d, want 0", downstreamCalls.Load())
	}
	if snapshot := limiter.Snapshot(); snapshot.Rejections != 1 || snapshot.Samples != 0 {
		t.Fatalf("limiter snapshot = %+v", snapshot)
	}
}

func TestEachHedgeAttemptRequiresAdmissionWithoutPollutingLearning(t *testing.T) {
	limiter := mustFixedLimiter(t)
	budget, err := hedge.NewOutstandingBudget(1)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := hedge.NewPolicy(hedge.Config[struct{}]{
		MaxHedges: 1, ReplaySafe: true, Delay: time.Millisecond,
		TotalTimeout: time.Second, CleanupTimeout: time.Second,
		Clock: hedge.RealClock{}, Budget: budget, Resource: "dependency",
		Classifier: hedge.ClassifyFunc[struct{}](func(_ context.Context, result hedge.AttemptResult[struct{}]) (hedge.Classification, error) {
			switch {
			case result.Err == nil:
				return hedge.ClassificationSuccess, nil
			case errors.Is(result.Err, concurrencylimit.ErrLimitExceeded):
				return hedge.ClassificationCanceled, nil
			default:
				return hedge.ClassificationFailure, nil
			}
		}),
		Disposer:           hedge.DisposeFunc[struct{}](func(context.Context, struct{}) error { return nil }),
		FactoryFailureMode: hedge.FactoryFailureStop,
	})
	if err != nil {
		t.Fatal(err)
	}

	originalStarted := make(chan struct{})
	releaseOriginal := make(chan struct{})
	var downstreamCalls atomic.Uint64
	factory := hedge.AttemptFactoryFunc[struct{}](func(info hedge.AttemptInfo) (hedge.Attempt[struct{}], string, error) {
		return func(ctx context.Context) (struct{}, error) {
			return concurrencylimit.Execute(ctx, limiter, func(context.Context) (struct{}, error) {
				downstreamCalls.Add(1)
				if !info.Hedge {
					close(originalStarted)
					<-releaseOriginal
				}
				return struct{}{}, nil
			})
		}, "dependency", nil
	})

	type execution struct {
		report hedge.Report
		err    error
	}
	completed := make(chan execution, 1)
	go func() {
		_, report, executeErr := hedge.Do(context.Background(), policy, factory)
		completed <- execution{report: report, err: executeErr}
	}()
	select {
	case <-originalStarted:
	case <-time.After(time.Second):
		t.Fatal("original attempt did not start")
	}
	waitForRejection(t, limiter)
	close(releaseOriginal)

	var result execution
	select {
	case result = <-completed:
	case <-time.After(time.Second):
		t.Fatal("hedged execution did not finish")
	}
	if result.err != nil {
		t.Fatal(result.err)
	}
	if result.report.AttemptsStarted != 2 || result.report.HedgesStarted != 1 || downstreamCalls.Load() != 1 {
		t.Fatalf("hedge report = %+v, downstream calls = %d", result.report, downstreamCalls.Load())
	}
	if err = result.report.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if snapshot := limiter.Snapshot(); snapshot.Rejections != 1 || snapshot.Outcomes.Success != 1 || snapshot.Samples != 1 {
		t.Fatalf("limiter snapshot = %+v", snapshot)
	}
	if budget.Outstanding() != 0 {
		t.Fatalf("hedge budget outstanding = %d", budget.Outstanding())
	}
}

func mustFixedLimiter(t *testing.T) *concurrencylimit.Limiter {
	t.Helper()
	limiter, err := concurrencylimit.New(concurrencylimit.Config{
		MinLimit: 1, MaxLimit: 1, InitialLimit: 1,
		Algorithm: concurrencylimit.NewFixedAlgorithm(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return limiter
}

func waitForRejection(t *testing.T, limiter *concurrencylimit.Limiter) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if limiter.Snapshot().Rejections == 1 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("hedge attempt did not reach local admission")
}
