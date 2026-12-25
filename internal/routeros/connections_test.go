package routeros

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFirewallConnectionsFallBackToPlainListingOnNotFound(t *testing.T) {
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.RawQuery != "" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":404,"message":"Not Found"}`))
			return
		}
		_, _ = w.Write([]byte(`[{".id":"*1","src-address":"192.0.2.1"}]`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "user", "secret")
	connections, err := client.FirewallConnectionsV4(context.Background())
	if err != nil || len(connections) != 1 || connections[0].SrcAddress != "192.0.2.1" {
		t.Fatalf("connections = %+v, err = %v", connections, err)
	}
	if len(queries) != 2 || queries[0] == "" || queries[1] != "" {
		t.Fatalf("queries = %q, want a field-limited read followed by a plain one", queries)
	}
}
