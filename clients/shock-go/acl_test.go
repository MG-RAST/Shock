package shock

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The server routes /node/{id}/acl/ only with the trailing slash.
func TestGetAclPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/node/n1/acl/" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		w.Write([]byte(`{"status":200,"data":{"owner":"u1"},"error":null}`))
	}))
	defer srv.Close()
	acl, err := New(srv.URL).GetAcl(context.Background(), "n1")
	if err != nil || acl.Owner != "u1" {
		t.Errorf("GetAcl = %+v, %v", acl, err)
	}
}
