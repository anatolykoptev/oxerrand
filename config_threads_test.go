package main

import "testing"

// TestInitThreadsClient_RejectsSchemelessWowaURL pins that a THREADS_WOWA_URL
// without an http(s) scheme (or with no host) disables the threads client at
// startup through threadsInitErr, instead of returning a client that fails
// every tool call later.
func TestInitThreadsClient_RejectsSchemelessWowaURL(t *testing.T) {
	prevErr := threadsInitErr
	t.Cleanup(func() { threadsInitErr = prevErr })

	t.Run("schemeless URL is rejected", func(t *testing.T) {
		t.Setenv("THREADS_WOWA_URL", "renderer.example:8080")
		threadsInitErr = nil
		client := initThreadsClient()
		if client != nil {
			t.Errorf("client = %v, want nil for schemeless THREADS_WOWA_URL", client)
		}
		if threadsInitErr == nil {
			t.Error("threadsInitErr = nil, want non-nil for schemeless THREADS_WOWA_URL")
		}
	})

	t.Run("absolute http URL builds the client", func(t *testing.T) {
		t.Setenv("THREADS_WOWA_URL", "http://renderer.example:8080")
		threadsInitErr = nil
		client := initThreadsClient()
		if threadsInitErr != nil {
			t.Errorf("threadsInitErr = %v, want nil for absolute http THREADS_WOWA_URL", threadsInitErr)
		}
		if client == nil {
			t.Error("client = nil, want non-nil for absolute http THREADS_WOWA_URL")
		}
	})
}
