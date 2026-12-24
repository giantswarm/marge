package cmd

import (
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestConformance runs mcp-toolkit's MCP conformance scenarios against a served
// marge as a signed-in person. MCP_CONFORMANCE_RUNNER is the absolute path of
// mcp-toolkit's conformance/run.sh, which reads the CONFORMANCE_* variables.
func TestConformance(t *testing.T) {
	runner := os.Getenv("MCP_CONFORMANCE_RUNNER")
	if runner == "" {
		t.Skip("MCP_CONFORMANCE_RUNNER is not set")
	}
	url, person := serveMCP(t)

	run := exec.CommandContext(t.Context(), runner, url)
	run.Env = append(os.Environ(), "CONFORMANCE_TOKEN="+person)
	run.Stdout, run.Stderr = os.Stdout, os.Stderr
	require.NoError(t, run.Run())
}
