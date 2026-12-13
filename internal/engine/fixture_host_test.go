package engine

// fixtureHost is the public-looking host name tests use with
// fetch.WithTestNetwork(t, addr). go-engine's destination guard refuses loopback and
// private literals, so a test that fetches from a local httptest server names
// this host in the URL and lets WithTestNetwork route the connection to the
// server's listener.
const fixtureHost = "fixture.test"
