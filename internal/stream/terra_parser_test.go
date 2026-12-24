package stream_test

import (
	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/stream"
)

// The Terra benchmark and resolution tests in package stream parse model
// output with the production parser. Package agent imports stream, so the
// wiring lives in this external test package.
func init() { stream.ParseFastCommand = agent.ParseFastCommand }
