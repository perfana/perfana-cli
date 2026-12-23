package scheduler

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"perfana-cli/logger"
	"sort"
	"strings"
	"syscall"
	"time"

	"perfana-cli/perfana_client"
)

type stopReason int

const (
	stopNormal  stopReason = iota
	stopSignal             // SIGINT / SIGTERM
	stopUIAbort            // abort flag set on test run via Perfana UI
)

// Variables so the tests can shorten them.
var (
	resultPollInterval = 10 * time.Second
	completionTimeout  = 1 * time.Minute
	analysisTimeout    = 30 * time.Minute
	// Perfana's data sanity check can still mark the run invalid just after the
	// analysis statuses are final, so the result is read again after this delay.
	resultSettleDelay = 20 * time.Second
)

const maxResultErrors = 30 // consecutive failed polls, about 5 min

// EventScheduler orchestrates the full test lifecycle:
// BeforeTest → StartTest → KeepAlive loop (+ scheduled events) → CheckResults → AfterTest
type EventScheduler struct {
	Client               *perfana_client.PerfanaClient
	Events               []Event
	ScheduleEntries      []ScheduleEntry
	KeepAliveIntervalSec int
	TestDurationSec      int
	TestContext          TestContext
	FailOnError          bool

	testRunID string
}

// Run executes the full event lifecycle. It blocks until the test completes,
// is aborted by signal, or a fatal error occurs.
func (s *EventScheduler) Run() error {
	// 1. Initialize Perfana session
	testRunID, err := s.Client.Init()
	if err != nil {
		return fmt.Errorf("perfana init failed: %w", err)
	}
	s.testRunID = testRunID
	s.TestContext.TestRunID = testRunID
	logger.Info("session initialized", "testRunId", testRunID)

	// 2. BeforeTest on all events
	if err := s.runLifecyclePhase("BeforeTest", func(e Event) error {
		return e.BeforeTest(s.TestContext)
	}); err != nil {
		return err
	}

	// 3. StartTest on all events
	if err := s.runLifecyclePhase("StartTest", func(e Event) error {
		return e.StartTest(s.TestContext)
	}); err != nil {
		s.runAbort()
		return err
	}

	// Send initial test event to Perfana
	if err := s.sendTestEvent(false); err != nil {
		logger.Warn("failed to send initial test event", "err", err)
	}

	// 4. KeepAlive loop with signal handling and scheduled events
	reason := s.runKeepAliveLoop()

	switch reason {
	case stopSignal:
		// 5a. Local signal abort: notify events and Perfana.
		s.runAbort()
		if err := s.Client.AbortTest(s.testRunID, s.buildAdditionalData()); err != nil {
			logger.Warn("failed to send abort", "err", err)
		}
		logger.Info("test aborted by signal")
		return fmt.Errorf("test aborted by signal")

	case stopUIAbort:
		// 5b. UI abort: Perfana already owns the abort state; notify events, then
		// fetch analysis results the same way a completed run would.
		s.runAbort()

		if err := s.runLifecyclePhase("CheckResults", func(e Event) error {
			return e.CheckResults(s.TestContext)
		}); err != nil {
			logger.Warn("check results error", "err", err)
		}

		if err := s.checkPerfanaResults(); err != nil {
			_ = s.runLifecyclePhase("AfterTest", func(e Event) error {
				return e.AfterTest(s.TestContext)
			})
			return err
		}

		_ = s.runLifecyclePhase("AfterTest", func(e Event) error {
			return e.AfterTest(s.TestContext)
		})
		logger.Info("test aborted from UI, analysis complete")
		return nil
	}

	// 5c. Normal completion: send completed event to Perfana
	if err := s.sendTestEvent(true); err != nil {
		logger.Warn("failed to send completion event", "err", err)
	}

	// 6. CheckResults on all events. A failure is returned only after the Perfana
	// results are reported and AfterTest cleanup has run.
	checkErr := s.runLifecyclePhase("CheckResults", func(e Event) error {
		return e.CheckResults(s.TestContext)
	})
	if checkErr != nil {
		logger.Warn("check results error", "err", checkErr)
	}

	// Check Perfana results
	if err := s.checkPerfanaResults(); err != nil {
		// Run AfterTest before returning the failure so cleanup still happens.
		_ = s.runLifecyclePhase("AfterTest", func(e Event) error {
			return e.AfterTest(s.TestContext)
		})
		return errors.Join(checkErr, err)
	}

	// 7. AfterTest on all events
	if err := s.runLifecyclePhase("AfterTest", func(e Event) error {
		return e.AfterTest(s.TestContext)
	}); err != nil {
		logger.Warn("after test error", "err", err)
	}

	if checkErr != nil {
		return checkErr
	}

	logger.Info("test completed")
	return nil
}

// runLifecyclePhase calls fn on each event in order. If failOnError is true,
// the first error stops execution.
func (s *EventScheduler) runLifecyclePhase(phase string, fn func(Event) error) error {
	for _, event := range s.Events {
		if err := fn(event); err != nil {
			logger.Warn("event error", "phase", phase, "event", event.Name(), "err", err)
			if s.FailOnError {
				return fmt.Errorf("%s failed for event %s: %w", phase, event.Name(), err)
			}
		}
	}
	return nil
}

// runKeepAliveLoop runs the keep-alive ticker, fires scheduled events at their times,
// and listens for SIGINT/SIGTERM. Returns the reason the loop stopped.
//
// The loop stops early when ALL events with continueOnKeepAliveParticipant=true
// have signaled done (consensus-based stop, matching the Java event-scheduler behavior).
func (s *EventScheduler) runKeepAliveLoop() stopReason {
	keepAliveInterval := time.Duration(s.KeepAliveIntervalSec) * time.Second
	if keepAliveInterval <= 0 {
		keepAliveInterval = 30 * time.Second
	}

	keepAliveTicker := time.NewTicker(keepAliveInterval)
	defer keepAliveTicker.Stop()

	// Signal handling
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigChan)

	// Prepare scheduled events sorted by delay
	scheduleTimers := s.startScheduleTimers()
	defer func() {
		for _, t := range scheduleTimers {
			t.Stop()
		}
	}()

	// Count keep-alive participants for consensus-based stop
	keepAliveParticipantCount := 0
	for _, event := range s.Events {
		if event.IsContinueOnKeepAliveParticipant() {
			keepAliveParticipantCount++
		}
	}
	if keepAliveParticipantCount > 0 {
		logger.Info("keep-alive participants registered", "count", keepAliveParticipantCount)
	}

	// Participants decide when the test ends, so the duration only stops tests
	// without them. A nil channel never fires.
	var testTimeout <-chan time.Time
	if keepAliveParticipantCount == 0 {
		testTimeout = time.After(time.Duration(s.TestDurationSec) * time.Second)
	}

	// Track which keep-alive participants have signaled done
	keepAliveParticipantsDone := make(map[string]bool)

	for {
		select {
		case <-testTimeout:
			logger.Info("test duration reached")
			return stopNormal

		case <-sigChan:
			logger.Info("signal received, aborting")
			return stopSignal

		case <-keepAliveTicker.C:
			if err := s.sendTestEvent(false); err != nil {
				logger.Warn("keep-alive failed", "err", err)
			}

			if status, err := s.Client.GetTestRunStatus(s.testRunID); err == nil && status.Abort {
				logger.Info("test run aborted from UI")
				return stopUIAbort
			}

			for _, event := range s.Events {
				if err := event.KeepAlive(s.TestContext); err != nil {
					if event.IsContinueOnKeepAliveParticipant() && !keepAliveParticipantsDone[event.Name()] {
						keepAliveParticipantsDone[event.Name()] = true
						logger.Info("participant done", "event", event.Name(), "done", len(keepAliveParticipantsDone), "total", keepAliveParticipantCount)
					} else if !keepAliveParticipantsDone[event.Name()] {
						logger.Warn("keep-alive error", "event", event.Name(), "err", err)
					}
				}
			}

			if keepAliveParticipantCount > 0 && len(keepAliveParticipantsDone) >= keepAliveParticipantCount {
				logger.Info("all participants done, stopping")
				return stopNormal
			}
		}
	}
}

// startScheduleTimers creates time.Timer instances for each scheduled event entry.
// When a timer fires, it calls OnEvent on the matching event and posts to Perfana /events.
func (s *EventScheduler) startScheduleTimers() []*time.Timer {
	// Sort by delay for predictable ordering
	sorted := make([]ScheduleEntry, len(s.ScheduleEntries))
	copy(sorted, s.ScheduleEntries)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Delay < sorted[j].Delay
	})

	var timers []*time.Timer
	for _, entry := range sorted {
		entry := entry // capture
		t := time.AfterFunc(time.Duration(entry.Delay)*time.Second, func() {
			logger.Info("firing scheduled event", "event", entry.EventName, "delaySeconds", entry.Delay)

			for _, event := range s.Events {
				if event.Name() == entry.EventName {
					if err := event.OnEvent(s.TestContext, entry.Settings); err != nil {
						logger.Warn("scheduled event error", "event", entry.EventName, "err", err)
					}
					break
				}
			}

			title := entry.EventName
			if entry.Description != "" {
				title = entry.Description
			}
			perfanaEvent := perfana_client.PerfanaEvent{
				SystemUnderTest: s.TestContext.SystemUnderTest,
				TestEnvironment: s.TestContext.Environment,
				Workload:        s.TestContext.Workload,
				Title:           title,
				Description:     fmt.Sprintf("Scheduled event: %s", entry.EventName),
				Tags:            s.TestContext.Tags,
			}
			if _, err := s.Client.SendPerfanaEvent(perfanaEvent); err != nil {
				logger.Warn("failed to post event", "event", entry.EventName, "err", err)
			}
		})
		timers = append(timers, t)
	}

	return timers
}

// runAbort calls AbortTest on all events.
func (s *EventScheduler) runAbort() {
	for _, event := range s.Events {
		if err := event.AbortTest(s.TestContext); err != nil {
			logger.Warn("abort error", "event", event.Name(), "err", err)
		}
	}
}

// checkPerfanaResults waits for Perfana's analysis, reports the results and
// returns an error unless the run passed or Perfana gave no verdict, so the CI
// job exits non-zero.
func (s *EventScheduler) checkPerfanaResults() error {
	result, err := s.waitForResult()
	if result != nil {
		s.logTestRunResult(result)
		s.reportCheckResults(result)
		s.reportAdaptResults(result)
		s.printDeepLink(result)
	}
	if err != nil {
		return err
	}
	return verdict(result)
}

// verdict turns Perfana's own result into the outcome of the run.
func verdict(result *perfana_client.TestRunResult) error {
	if checks, adapt := analysisStatus(result); checks == "ERROR" || adapt == "FAILED" {
		return fmt.Errorf("perfana could not analyse the test run: evaluatingChecks=%s evaluatingAdapt=%s", checks, adapt)
	}
	if result.Valid != nil && !*result.Valid {
		return fmt.Errorf("perfana marked the test run invalid: %s", strings.Join(result.ReasonsNotValid, "; "))
	}
	overall := overallResult(result)
	if overall == nil {
		logger.Warn("Perfana gave no verdict: nothing judged this test run, so it is not failed", "test_run_id", result.TestRunID)
		return nil
	}
	if !*overall {
		return errors.New("perfana's overall result is FAIL")
	}
	return nil
}

func overallResult(result *perfana_client.TestRunResult) *bool {
	if result.ConsolidatedResult == nil {
		return nil
	}
	return result.ConsolidatedResult.Overall
}

func analysisStatus(result *perfana_client.TestRunResult) (checks, adapt string) {
	if result.Status == nil {
		return "", ""
	}
	return result.Status.EvaluatingChecks, result.Status.EvaluatingAdapt
}

// analysisFinal reports whether both analyses ended. An absent status is not
// final: evaluatingAdapt only appears some time after the SLO checks are done.
func analysisFinal(result *perfana_client.TestRunResult) bool {
	checks, adapt := analysisStatus(result)
	checksFinal := checks == "COMPLETED" || checks == "NOT_CONFIGURED" || checks == "ERROR"
	adaptFinal := adapt == "COMPLETED" || adapt == "NO_BASELINES_FOUND" || adapt == "FAILED"
	return checksFinal && adaptFinal
}

// waitForResult polls until the run is completed and its analysis is final,
// retrying on API errors. On a timeout it returns an error together with the
// last known result, which is nil if there never was one.
func (s *EventScheduler) waitForResult() (*perfana_client.TestRunResult, error) {
	var last *perfana_client.TestRunResult
	start := time.Now()
	failures := 0
	settled := false
	for {
		delay := resultPollInterval
		result, err := s.Client.GetTestRunStatus(s.testRunID)
		if err != nil {
			failures++
			if failures >= maxResultErrors {
				return last, fmt.Errorf("could not get the test run result from Perfana: %w", err)
			}
			logger.Warn("failed to get test run result, retrying", "attempt", failures, "max", maxResultErrors, "err", err)
		} else {
			failures = 0
			last = result
			checks, adapt := analysisStatus(result)
			switch {
			case !result.Completed:
				if time.Since(start) > completionTimeout {
					return last, fmt.Errorf("no result: Perfana did not complete the test run within %s", completionTimeout)
				}
				logger.Info("test run not yet completed, retrying", "test_run_id", s.testRunID)
			case !analysisFinal(result):
				settled = false
				logger.Info("waiting for analysis", "evaluatingChecks", checks, "evaluatingAdapt", adapt)
			case settled:
				return result, nil
			default:
				settled = true
				delay = resultSettleDelay
			}
		}
		if time.Since(start) > analysisTimeout {
			return last, fmt.Errorf("no result: Perfana did not finish the analysis within %s", analysisTimeout)
		}
		time.Sleep(delay)
	}
}

func (s *EventScheduler) logTestRunResult(result *perfana_client.TestRunResult) {
	logger.Info("test run result",
		"test_run_id", result.TestRunID,
		"system", result.SystemsUnderTest.Name,
		"environment", result.TestEnvironment,
		"workload", result.Workload,
		"release", result.ApplicationRelease,
		"duration_s", result.Duration,
		"valid", passFail(result.Valid, "true", "false", "unknown"),
		"consolidated_result", passFail(overallResult(result), "PASS", "FAIL", "no verdict"),
		"changepoint", result.IsChangepoint,
	)
}

func passFail(b *bool, yes, no, unknown string) string {
	if b == nil {
		return unknown
	}
	if *b {
		return yes
	}
	return no
}

func (s *EventScheduler) reportCheckResults(result *perfana_client.TestRunResult) {
	checks, err := s.Client.GetCheckResults(
		s.testRunID,
		result.SystemsUnderTest.Name,
		result.TestEnvironment,
		result.Workload,
	)
	if err != nil {
		logger.Warn("failed to get check results", "err", err)
		return
	}

	count := map[string]int{}
	for _, c := range checks {
		count[passFail(c.MeetsRequirement, "PASS", "FAIL", "NOT JUDGED")]++
	}

	fmt.Fprintf(os.Stdout, "\n── SLO Check Results ─────────────────────────────────────────\n")
	fmt.Fprintf(os.Stdout, "   total=%-4d  pass=%-4d  fail=%-4d  not judged=%d\n\n",
		len(checks), count["PASS"], count["FAIL"], count["NOT JUDGED"])
	for _, c := range checks {
		status := passFail(c.MeetsRequirement, "PASS", "FAIL", "NOT JUDGED")
		fmt.Fprintf(os.Stdout, "   [%s]  %-55s  avg=%-12s  req: %s %.4g %s\n",
			status,
			truncate(c.DashboardLabel+" / "+c.PanelTitle, 55),
			c.PanelAverage,
			c.Requirement.Operator, c.Requirement.Value, c.MetricUnit,
		)
	}
	fmt.Fprintln(os.Stdout)
}

// ignoredRegressionReason says why a regression does not fail the run, or
// returns "" when it does.
func ignoredRegressionReason(result *perfana_client.TestRunResult) string {
	cfg := result.AdaptConfig
	overall := overallResult(result)
	switch {
	case cfg.Mode == "BASELINE":
		return "the workload is in Baseline mode"
	case cfg.DifferencesAccepted == "ACCEPTED":
		return "it was accepted in Perfana"
	case cfg.DifferencesAccepted != "DENIED" && cfg.FailTestRun != nil && !*cfg.FailTestRun:
		return "the workload does not fail test runs on a regression"
	case overall != nil && *overall:
		return "Perfana's overall result is PASS"
	}
	return ""
}

func (s *EventScheduler) reportAdaptResults(result *perfana_client.TestRunResult) {
	adapt, err := s.Client.GetAdaptConclusion(s.testRunID)
	if err != nil {
		logger.Warn("failed to get adapt conclusion", "err", err)
		return
	}
	if adapt == nil {
		logger.Info("no adapt conclusion available", "test_run_id", s.testRunID)
		return
	}

	isBaseline := result.AdaptConfig.Mode == "BASELINE"

	fmt.Fprintf(os.Stdout, "── Adapt Results ─────────────────────────────────────────────\n")
	fmt.Fprintf(os.Stdout, "   conclusion=%-12s  mode=%-10s  regressions=%-4d  improvements=%-4d  differences=%d\n\n",
		adapt.Conclusion, result.AdaptConfig.Mode,
		len(adapt.Regressions), len(adapt.Improvements), len(adapt.Differences),
	)

	if isBaseline && len(adapt.Regressions) > 0 {
		fmt.Fprintf(os.Stdout, "   %d regression(s) accepted as variability (baseline mode)\n", len(adapt.Regressions))
	} else {
		for _, r := range adapt.Regressions {
			fmt.Fprintf(os.Stdout, "   [REGRESSION]  %-55s  %s vs %s  (%+.1f%%)\n",
				truncate(r.Dashboard+" / "+r.Panel+" / "+r.MetricName, 55),
				fmt.Sprintf("%.4g %s", r.Current, r.Unit),
				fmt.Sprintf("%.4g %s", r.Baseline, r.Unit),
				r.ChangePct,
			)
		}
	}

	for _, i := range adapt.Improvements {
		fmt.Fprintf(os.Stdout, "   [IMPROVEMENT] %-55s  %s vs %s  (%+.1f%%)\n",
			truncate(i.Dashboard+" / "+i.Panel+" / "+i.MetricName, 55),
			fmt.Sprintf("%.4g %s", i.Current, i.Unit),
			fmt.Sprintf("%.4g %s", i.Baseline, i.Unit),
			i.ChangePct,
		)
	}
	if adapt.Conclusion == "REGRESSION" {
		if reason := ignoredRegressionReason(result); reason != "" {
			fmt.Fprintf(os.Stdout, "   Regression found, but it does not fail the run: %s\n", reason)
		}
	}
	fmt.Fprintln(os.Stdout)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

func (s *EventScheduler) printDeepLink(result *perfana_client.TestRunResult) {
	appUrl := s.Client.AppUrl()
	if appUrl == "" {
		return
	}
	orgID, err := s.Client.GetDefaultOrganizationID()
	if err != nil {
		logger.Warn("failed to fetch organization ID for deep link", "err", err)
		return
	}
	link := fmt.Sprintf("%s/test-runs/%s?system=%s&environment=%s&workload=%s",
		appUrl, s.testRunID,
		result.SystemsUnderTest.Name, result.TestEnvironment, result.Workload,
	)
	if orgID != "" {
		link += "&organizationId=" + orgID
	}
	fmt.Fprintf(os.Stdout, "── Perfana ───────────────────────────────────────────────────\n")
	fmt.Fprintf(os.Stdout, "   %s\n\n", link)
}

// sendTestEvent sends a keep-alive or completion event to Perfana.
func (s *EventScheduler) sendTestEvent(completed bool) error {
	return s.Client.TestEvent(s.testRunID, s.buildAdditionalData(), completed)
}

// buildAdditionalData constructs the additional data map for TestEvent calls.
func (s *EventScheduler) buildAdditionalData() map[string]interface{} {
	data := map[string]interface{}{
		"tags": s.TestContext.Tags,
	}
	if s.TestContext.Version != "" {
		data["version"] = s.TestContext.Version
	}
	if s.TestContext.Annotations != "" {
		data["annotations"] = s.TestContext.Annotations
	}
	if s.TestContext.AnalysisStartOffset > 0 {
		data["analysisStartOffset"] = s.TestContext.AnalysisStartOffset
	}
	if s.TestContext.AnalysisEndOffset > 0 {
		data["analysisEndOffset"] = s.TestContext.AnalysisEndOffset
	}
	if s.TestContext.Duration > 0 {
		data["duration"] = s.TestContext.Duration
	}
	if s.TestContext.BuildResultsUrl != "" {
		data["cibuildResultsUrl"] = s.TestContext.BuildResultsUrl
	}
	if len(s.TestContext.DeepLinks) > 0 {
		data["deepLinks"] = s.TestContext.DeepLinks
	}
	if len(s.TestContext.AdditionalSutMonitoring) > 0 {
		data["additionalSutMonitoring"] = s.TestContext.AdditionalSutMonitoring
	}
	if len(s.TestContext.Variables) > 0 {
		vars := make([]perfana_client.Variable, 0, len(s.TestContext.Variables))
		for k, v := range s.TestContext.Variables {
			vars = append(vars, perfana_client.Variable{Placeholder: k, Value: v})
		}
		data["variables"] = vars
	}
	return data
}
