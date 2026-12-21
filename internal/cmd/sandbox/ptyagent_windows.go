//go:build windows

package sandbox

import (
	"os"

	agentfleet "github.com/hoaitan/agentfleet"
)

// newSessionAgent returns agentfleet's PTY agent. Windows sessions cannot be
// handed over across a restart (there is no execve), so there is no
// handoffPTY.
func newSessionAgent(command []string, cfg agentfleet.AgentConfig) (ag agentfleet.Agent, hp handoffPTY) {
	return agentfleet.NewPtyAgent(command, cfg), nil
}

// adoptSessionAgent is never reached on Windows: no hand-over is ever written.
func adoptSessionAgent(_ *os.File, _ int, _ bool) (ag agentfleet.Agent, hp handoffPTY) {
	return nil, nil
}
