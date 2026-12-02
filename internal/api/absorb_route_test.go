package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAbsorbIsOnAdminAPIPrefix(t *testing.T) {
	srv := NewServer(nil, nil)
	for path, want := range map[string]int{
		"/admin/api/users/u/orgs/o/absorb-private": http.StatusUnauthorized,
		"/admin/users/u/orgs/o/absorb-private":     http.StatusNotFound,
	} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
		if rec.Code != want {
			t.Errorf("POST %s = %d, want %d", path, rec.Code, want)
		}
	}
}
