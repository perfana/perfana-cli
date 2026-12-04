package events

import (
	"strings"
	"testing"

	"perfana-cli/scheduler"
)

func TestCollectVersion(t *testing.T) {
	ctx := scheduler.TestContext{SystemUnderTest: "app", Variables: map[string]string{"tier": "fe"}}
	got, err := CollectVersion("echo '  __systemUnderTest__-__tier__-1.2.3  '", ctx)
	if err != nil || got != "app-fe-1.2.3" {
		t.Fatalf("got %q, %v; want app-fe-1.2.3", got, err)
	}
	for _, cmd := range []string{"false", "true", "printf '%0256d' 0", "echo " + strings.Repeat("x", 300)} {
		if v, err := CollectVersion(cmd, ctx); err == nil {
			t.Errorf("%q: want an error, got %q", cmd, v)
		}
	}
}
