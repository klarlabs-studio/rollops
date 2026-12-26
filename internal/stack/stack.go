// Package stack documents the Klarlatz/OSS libraries RollOps is built on and
// where each one is used. It imports none of them: a module is a dependency
// only where a package uses it.
//
//	statekit  rollout lifecycle and step statecharts (internal/rollout, internal/progressive, internal/engine)
//	fortify   resilience: retry, circuit breaker (internal/step, internal/security)
//	bolt      structured audit logging (internal/audit)
//	mcp       MCP server for the agent surface (internal/mcp, cmd/rollopsd)
//
// RollOps requires no sibling tool (mnemos, kiln, warden, nox, netrun, roady,
// …): it installs, starts and does its whole job without them. It may work
// with one when the operator chooses that integration, such as a warden
// source gate or kiln as an allowed builder, but none is compiled in or the
// only choice. internal/stack/standalone_test.go checks go.mod.
package stack
