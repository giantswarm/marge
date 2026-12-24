package cmd

import (
	"strings"
	"sync"
	"testing"

	"github.com/giantswarm/mcp-toolkit/tooldesc"

	tooldescmcpgo "github.com/giantswarm/mcp-toolkit/tooldesc/mcpgo"
	"github.com/giantswarm/mcp-toolkit/tooldesc/tooldesctest"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"

	gh "github.com/giantswarm/marge/internal/github"
)

// docsServer registers every tool; both transports register the same ones.
var docsServer = sync.OnceValue(func() *server.MCPServer {
	return newMCPServer(gh.NewClient)
})

// TestToolsDocIsCurrent keeps docs/tools.md — every tool's description and
// input schema as a model reads them — equal to the registered tools.
// TOOLS_DOC_UPDATE=1 rewrites the file (`make tools-doc`).
func TestToolsDocIsCurrent(t *testing.T) {
	page, err := tooldescmcpgo.RenderServerDoc(docsServer(), "# The tools\n\nGenerated from the registered tools (`make tools-doc`); through muster every tool is `x_marge_<name>`. "+
		"Both transports, stdio and streamable-http, register the same tools.")
	require.NoError(t, err)
	tooldesctest.AssertDocFile(t, "../docs/tools.md", page)
}

// TestToolDescriptionBudgets holds the registered descriptions to the
// budget of giantswarm/giantswarm#38592.
func TestToolDescriptionBudgets(t *testing.T) {
	require.NoError(t, tooldescmcpgo.CheckServer(docsServer(), tooldesc.DefaultBudget))
}

// TestToolConventions holds the tools to mcp-toolkit's conventions, except
// that their arguments are snake_case, which callers depend on.
func TestToolConventions(t *testing.T) {
	err := tooldescmcpgo.CheckServerConventions(docsServer(), tooldesc.Conventions{})
	if err == nil {
		return
	}
	for violation := range strings.SplitSeq(err.Error(), "\n") {
		require.Contains(t, violation, "is not camelCase")
	}
}
