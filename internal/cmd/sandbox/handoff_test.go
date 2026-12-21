package sandbox

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sampleHandoffState() *handoffState {
	return &handoffState{
		Format:      handoffFormat,
		SandboxID:   "sb-1",
		SandboxName: "Mac mini",
		WorkspaceID: "ws-1",
		FromVersion: "1.4.0",
		WrittenAt:   time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC),
		Sessions: []handoffSession{
			{
				ID: "s-1", Name: "Fix login", Command: "claude", Token: "tok-1",
				Cols: 120, Rows: 40, Pid: 4242, FD: 7,
				StartedAt: time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC),
				Buffered:  []byte("\x1b[1mhello\x1b[0m"),
			},
			{ID: "s-2", Name: "Idle", Command: "bash", Token: "tok-2", Pid: 4343, FD: 8, Exited: true},
		},
	}
}

func TestHandoffRoundTrip(t *testing.T) {
	in := sampleHandoffState()
	var buf bytes.Buffer
	require.NoError(t, encodeHandoff(&buf, in))

	out, err := decodeHandoff(&buf, "sb-1")
	require.NoError(t, err)
	assert.Equal(t, in, out)
}

func TestHandoffRoundTripLargeBuffer(t *testing.T) {
	in := sampleHandoffState()
	big := make([]byte, 10<<20) // a full default --session-buffer
	for i := range big {
		big[i] = byte(i % 251)
	}
	in.Sessions[0].Buffered = big
	var buf bytes.Buffer
	require.NoError(t, encodeHandoff(&buf, in))

	out, err := decodeHandoff(&buf, "sb-1")
	require.NoError(t, err)
	assert.True(t, bytes.Equal(big, out.Sessions[0].Buffered), "a full session buffer must survive byte for byte")
}

func TestDecodeHandoffRejectsUnknownFormat(t *testing.T) {
	in := sampleHandoffState()
	in.Format = 2
	var buf bytes.Buffer
	require.NoError(t, encodeHandoff(&buf, in))

	_, err := decodeHandoff(&buf, "sb-1")
	assert.ErrorContains(t, err, "format")
}

func TestDecodeHandoffRejectsOtherSandbox(t *testing.T) {
	in := sampleHandoffState()
	in.SandboxID = "sb-a"
	var buf bytes.Buffer
	require.NoError(t, encodeHandoff(&buf, in))

	_, err := decodeHandoff(&buf, "sb-b")
	assert.Error(t, err, "a hand-over written for another sandbox must not be adopted")
}

func TestHandoffCheckCommand(t *testing.T) {
	run := func(args ...string) error {
		cmd := newHandoffCheckCommand()
		cmd.SetArgs(args)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		return cmd.Execute()
	}
	assert.NoError(t, run("--format", "1"))
	assert.Error(t, run("--format", "2"))
	assert.True(t, newHandoffCheckCommand().Hidden, "handoff-check is internal and must stay out of --help")
}
