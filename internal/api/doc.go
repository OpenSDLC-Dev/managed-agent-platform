// Package api serves the control plane over HTTP. Authentication runs before
// ServeMux so path cleaning and redirects cannot answer an unauthenticated request.
//
// dispatchLoginAuth handles private browser routes. A browser session reaches
// managed resources only through the private proxy, which retains the human
// actor and the resource's role checks. Cookies never authenticate public /v1
// requests or machine endpoints.
//
// dispatchAuth selects the credential and resource scope for public and machine
// routes. Management uses owned keys. Workers use environment keys or scoped
// work tokens, and egress gates use per-session gate tokens. Keep RoleNone on
// machine-only registrations. An escaped spelling can miss the dispatcher and
// still match a decoded ServeMux pattern (TestAnEncodedPathCannotSlipPastTheWorkLane).
//
// Worker access to shared routes also depends on the resource and operation.
// See envauth.go and worktokenauth.go for scope checks and events.NormalizeInbound
// for the partition between worker tool results and management events.
//
// The public Managed Agents API accepts anthropic-version, anthropic-beta and
// ?beta=true without selecting a client release. See docs/DIVERGENCES.md for
// protocol differences and acceptance/client_compat_test.go for tested clients.
package api
