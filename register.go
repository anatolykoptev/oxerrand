package main

import "github.com/modelcontextprotocol/go-sdk/mcp"

// registerTools registers all MCP tool handlers on the server.
func registerTools(server *mcp.Server) {
	registerSmartSearch(server)
	registerRawSearch(server)
	registerURLRead(server)
	registerWPDevSearch(server)
	registerHNSearch(server)
	registerHFModelSearch(server)
	registerHFDatasetSearch(server)
	registerYouTube(server)
	registerOutlierPosts(server)
	registerFlightSearch(server)
	registerTwitterSearch(server)
	registerTwitter(server)
	registerThreads(server)
}
