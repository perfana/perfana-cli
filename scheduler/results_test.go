package scheduler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"perfana-cli/perfana_client"
)

func init() {
	resultPollInterval = time.Millisecond
	resultSettleDelay = time.Millisecond
	completionTimeout = 50 * time.Millisecond
	analysisTimeout = 200 * time.Millisecond
}

const (
	analysed   = `"completed":true,"valid":true,"status":{"evaluatingChecks":"COMPLETED","evaluatingAdapt":"COMPLETED"}`
	noSLOs     = `"completed":true,"valid":true,"status":{"evaluatingChecks":"NOT_CONFIGURED","evaluatingAdapt":"COMPLETED"}`
	regression = `{"conclusion":"REGRESSION","regressions":[{"metric_name":"p95"}]}`
)

// check runs checkPerfanaResults against a mock API that answers the status
// polls in order, repeating the last one. "502" answers with that error.
func check(t *testing.T, polls []string, slos, adapt string) (string, error) {
	t.Helper()
	n := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/check-results"):
			io.WriteString(w, "["+slos+"]")
		case strings.HasPrefix(r.URL.Path, "/api/adapt/conclusion/"):
			if adapt == "" {
				w.WriteHeader(http.StatusNotFound)
			}
			io.WriteString(w, adapt)
		default:
			poll := polls[n]
			if n < len(polls)-1 {
				n++
			}
			if poll == "502" {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			io.WriteString(w, "{"+poll+"}")
		}
	}))
	defer server.Close()

	client, err := perfana_client.NewClient(perfana_client.Configuration{ApiUrl: server.URL})
	if err != nil {
		t.Fatal(err)
	}

	stdout := os.Stdout
	out, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	os.Stdout = out
	defer func() { os.Stdout = stdout }()

	s := &EventScheduler{Client: client, testRunID: "run-1"}
	result := s.checkPerfanaResults()
	printed, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(printed), result
}

func TestExitCodeFollowsPerfana(t *testing.T) {
	const pass, fail, unjudged = `{"meets_requirement":true}`, `{"meets_requirement":false}`, `{"meets_requirement":null}`
	overall := func(v string) string { return `,"consolidated_result":{"overall":` + v + `}` }

	tests := []struct {
		name        string
		polls       []string
		slos, adapt string
		wantErr     string // "" = exit 0
		wantOut     string
	}{
		{"all pass", []string{analysed + overall("true")}, pass, `{"conclusion":"PASSED"}`, "", "[PASS]"},
		{"SLO fails", []string{analysed + overall("false")}, fail, "", "overall result is FAIL", "[FAIL]"},
		{"regression that counts", []string{analysed + overall("false")}, pass, regression, "overall result is FAIL", "[REGRESSION]"},
		{"regression that does not count", []string{analysed + overall("true") + `,"adapt_config":{"failTestRun":false}`}, pass, regression, "", "does not fail the run: the workload"},
		{"regression that does not count, no SLOs", []string{noSLOs + overall("null") + `,"adapt_config":{"failTestRun":false}`}, "", regression, "", "does not fail the run: the workload"},
		{"SLO not judged", []string{analysed + overall("true")}, unjudged, "", "", "[NOT JUDGED]"},
		{"regression accepted", []string{analysed + overall("true") + `,"adapt_config":{"differencesAccepted":"ACCEPTED"}`}, pass, regression, "", "it was accepted"},
		{"baseline mode, no SLOs", []string{noSLOs + overall("null") + `,"adapt_config":{"mode":"BASELINE"}`}, "", regression, "", "Baseline mode"},
		{"invalid", []string{strings.Replace(analysed, `"valid":true`, `"valid":false,"reasons_not_valid":["no data"]`, 1) + overall("true")}, pass, "", "invalid: no data", ""},
		{"marked invalid just after the analysis", []string{analysed + overall("true"), strings.Replace(analysed, `"valid":true`, `"valid":false`, 1) + overall("true")}, pass, "", "invalid", ""},
		{"analysis failed", []string{`"completed":true,"status":{"evaluatingChecks":"ERROR","evaluatingAdapt":"FAILED"}`}, "", "", "could not analyse", ""},

		{"anomaly detection not started yet", []string{
			`"completed":true,"status":{"evaluatingChecks":"COMPLETED"}` + overall("true"),
			analysed + overall("false"),
		}, pass, regression, "overall result is FAIL", "[REGRESSION]"},
		{"API error while waiting", []string{`"completed":true`, "502", analysed + overall("true")}, pass, "", "", "[PASS]"},
		{"API keeps failing", []string{"502"}, "", "", "could not get the test run result", ""},
		{"never completed", []string{`"completed":false`}, "", "", "did not complete the test run", ""},
		{"analysis never finishes", []string{`"completed":true,"status":{"evaluatingChecks":"IN_PROGRESS"}`}, "", "", "did not finish the analysis", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := check(t, tt.polls, tt.slos, tt.adapt)
			if tt.wantErr == "" && err != nil {
				t.Errorf("want exit 0, got %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Errorf("want error %q, got %v", tt.wantErr, err)
			}
			if !strings.Contains(out, tt.wantOut) {
				t.Errorf("want %q in output:\n%s", tt.wantOut, out)
			}
		})
	}
}
