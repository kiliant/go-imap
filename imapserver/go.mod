// The server framework is a nested module. It carries the same v1 promise as the
// root module, and every release tags both with one version number, root first.
// docs/RELEASING.md has the order, and the rule for when one of them needs v2.
//
// The require below is the one sanctioned exception to CLAUDE.md's
// zero-dependency rule: a self-referential dependency on our own root module,
// at a real released version rather than a replace directive. It names the root
// tag of the same release, which is published first and therefore contains
// everything this module imports.
module github.com/kiliant/go-imap/imapserver

go 1.24

require github.com/kiliant/go-imap v1.4.1
