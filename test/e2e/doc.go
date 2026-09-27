// Package e2e holds Lantern's end-to-end suite. The tests (build tag e2e)
// wire the real admission, breaker, cache, store, credentials, executor,
// metrics and controller against the local Docker Engine, with an in-process
// fake of GitHub's Actions service. See README.md for how to run them.
package e2e
