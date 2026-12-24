package cmd

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
)

// TestResultsMatchTheirOutputSchema: mcp-go refuses a result that breaks the
// schema its tool declares, so every shape a tool answers has to pass.
func TestResultsMatchTheirOutputSchema(t *testing.T) {
	cost := 1.5
	used := 3
	entry := SweepPREntry{}
	sweep := SweepResult{
		MargeVersion: "test", Rules: &SweepRules{}, Unhandled: []SweepUnhandled{{}}, Merged: []SweepPREntry{entry},
		RateLimit: &SweepRateLimit{}, RepositoriesFailed: []SweepRepoFailure{{}}, Findings: []SweepFinding{{}},
		RescueHandoff: &SweepHandoff{
			Budget:       SweepHandoffBudget{Used: &used, Remaining: &used},
			Repositories: []SweepHandoffRepo{{PRs: []SweepHandoffPR{{}}}},
			Refused:      []SweepHandoffRefuse{{}},
		},
	}
	teams := TeamQueues{Teams: []TeamQueue{{Team: "a", Result: &sweep}, {Team: "b", Error: "no team file"}}}

	for name, tc := range map[string]struct {
		tool  mcp.Tool
		value any
	}{
		"list of a scope":           {listTool(), sweep},
		"list of nothing":           {listTool(), SweepResult{}},
		"list of teams":             {listTool(), teams},
		"list of no teams":          {listTool(), TeamQueues{}},
		"sweep of a scope":          {sweepTool(), sweep},
		"sweep of teams":            {sweepTool(), teams},
		"remedy":                    {remedyTool(), sweep},
		"rescue":                    {rescueTool(), sweep},
		"rescue with nothing":       {rescueTool(), SweepResult{RescueHandoff: &SweepHandoff{Error: "no count"}}},
		"mark":                      {markTool(), MarkResult{CostUSD: &cost, DurationS: 3}},
		"mark without a cost":       {markTool(), MarkResult{}},
		"changelog":                 {changelogTool(), ChangelogResult{Entries: []ChangelogEntry{{PR: "o/r#1"}}}},
		"changelog without entries": {changelogTool(), ChangelogResult{}},
	} {
		t.Run(name, func(t *testing.T) {
			mcpServer := server.NewMCPServer("marge", "test", server.WithOutputSchemaValidation())
			mcpServer.AddTool(tc.tool, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return result(tc.value)
			})
			mcpClient, err := client.NewInProcessClient(mcpServer)
			require.NoError(t, err)
			t.Cleanup(func() { _ = mcpClient.Close() })
			_, err = mcpClient.Initialize(t.Context(), mcp.InitializeRequest{})
			require.NoError(t, err)
			request := mcp.CallToolRequest{}
			request.Params.Name = tc.tool.Name
			answer, err := mcpClient.CallTool(t.Context(), request)
			require.NoError(t, err)
			require.False(t, answer.IsError, "%v", answer.Content)
			require.NotNil(t, answer.StructuredContent)
			require.NotEmpty(t, answer.Content, "the JSON as text")
		})
	}
}
