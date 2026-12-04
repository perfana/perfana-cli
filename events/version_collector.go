package events

import (
	"fmt"
	"os/exec"
	"strings"
	"unicode/utf8"

	"perfana-cli/scheduler"
)

// CollectVersion runs a version-collector command and returns its trimmed output.
// It runs at startup, before the test run exists, so __testRunId__ is not available.
// The result is sent as "version" in /api/test, which Perfana stores as the application release.
func CollectVersion(command string, ctx scheduler.TestContext) (string, error) {
	out, err := exec.Command("sh", "-c", substituteVariables(command, ctx)).Output()
	if err != nil {
		return "", fmt.Errorf("version command failed: %w", err)
	}
	version := strings.TrimSpace(string(out))
	if version == "" {
		return "", fmt.Errorf("version command produced no output")
	}
	if n := utf8.RuneCountInString(version); n > 255 {
		return "", fmt.Errorf("version is %d characters, Perfana allows at most 255", n)
	}
	return version, nil
}
