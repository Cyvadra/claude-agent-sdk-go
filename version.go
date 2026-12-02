package claude

import "github.com/schlunsen/claude-agent-sdk-go/internal/transport"

// SDK version constants.
const (
	// Version is the current version of the Claude Agent SDK for Go.
	Version = transport.SDKVersion

	// MinimumCLIVersion is the minimum supported Claude Code CLI version.
	// The SDK requires at least this CLI version to function correctly.
	MinimumCLIVersion = transport.MinimumCLIVersion
)
