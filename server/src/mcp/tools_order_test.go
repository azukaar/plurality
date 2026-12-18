package mcp

import (
	"fmt"
	"sort"
	"testing"
)

func TestToolsRequestsOrderIsStable(t *testing.T) {
	const user = "order-test"
	mu.Lock()
	tools[user] = map[string]ToolInfo{}
	for i := 0; i < 50; i++ {
		info := ToolInfo{ServerName: "srv", Name: fmt.Sprintf("tool_%02d", i)}
		tools[user][info.NamespacedName()] = info
	}
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		delete(tools, user)
		mu.Unlock()
	})

	reqs := ToolsRequests(user)
	if len(reqs) < 50 || !sort.SliceIsSorted(reqs, func(i, j int) bool { return reqs[i].Function.Name < reqs[j].Function.Name }) {
		t.Fatalf("%d tools, not sorted by name", len(reqs))
	}
}
