// Command talentmcp is a small demo MCP server over stdio. It serves a
// fictional candidate pool (sample data, not real people) with two
// read-only tools, to show gotea discovering and calling MCP tools at
// runtime. Build it and point a config at it:
//
//	go build -o talentmcp ./examples/talentmcp
//	{"mcpServers": {"talent": {"command": "./talentmcp"}}}
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

//go:embed candidates.json
var data []byte

type Candidate struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Title    string   `json:"title"`
	Years    int      `json:"years"`
	Location string   `json:"location"`
	Skills   []string `json:"skills"`
	Summary  string   `json:"summary"`
}

type SearchIn struct {
	Skills   []string `json:"skills,omitempty" jsonschema:"skills the candidate must all have (case-insensitive), e.g. [\"go\",\"kubernetes\"]"`
	MinYears int      `json:"min_years,omitempty" jsonschema:"minimum years of experience"`
	Location string   `json:"location,omitempty" jsonschema:"substring of the location, e.g. \"Hyderabad\""`
}

type Match struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Title    string   `json:"title"`
	Years    int      `json:"years"`
	Location string   `json:"location"`
	Skills   []string `json:"skills"`
}

type SearchOut struct {
	Matches []Match `json:"matches"`
}

type GetIn struct {
	ID string `json:"id" jsonschema:"candidate id from search_candidates"`
}

func main() {
	var pool []Candidate
	if err := json.Unmarshal(data, &pool); err != nil {
		log.Fatal(err)
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "talent", Version: "0.1.0"}, nil)
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true}

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "search_candidates",
		Description: "Search the candidate pool by required skills, minimum years of experience and location. Returns matching candidates, most experienced first.",
		Annotations: ro,
	}, func(_ context.Context, _ *mcp.CallToolRequest, in SearchIn) (*mcp.CallToolResult, SearchOut, error) {
		out := SearchOut{Matches: []Match{}}
		for _, c := range pool {
			if c.Years < in.MinYears {
				continue
			}
			if in.Location != "" && !strings.Contains(strings.ToLower(c.Location), strings.ToLower(in.Location)) {
				continue
			}
			if !hasAll(c.Skills, in.Skills) {
				continue
			}
			out.Matches = append(out.Matches, Match{c.ID, c.Name, c.Title, c.Years, c.Location, c.Skills})
		}
		sort.SliceStable(out.Matches, func(i, j int) bool { return out.Matches[i].Years > out.Matches[j].Years })
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_candidate",
		Description: "Get the full profile of one candidate by id.",
		Annotations: ro,
	}, func(_ context.Context, _ *mcp.CallToolRequest, in GetIn) (*mcp.CallToolResult, Candidate, error) {
		for _, c := range pool {
			if strings.EqualFold(c.ID, in.ID) {
				return nil, c, nil
			}
		}
		return nil, Candidate{}, fmt.Errorf("no candidate with id %q", in.ID)
	})

	if err := srv.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		log.Fatal(err)
	}
}

func hasAll(have, want []string) bool {
	for _, w := range want {
		if !slices.ContainsFunc(have, func(h string) bool { return strings.EqualFold(h, strings.TrimSpace(w)) }) {
			return false
		}
	}
	return true
}
