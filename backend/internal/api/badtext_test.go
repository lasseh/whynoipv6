package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestBadText: text Postgres cannot store is the client's error, never the
// 500 that SQLSTATE 22021 turns into. The pool is nil, so a request that got
// as far as a query would panic into a 500.
func TestBadText(t *testing.T) {
	router := NewRouter(nil, Options{})
	for target, want := range map[string]int{
		"/domains?q=%00":              http.StatusBadRequest,
		"/domains?tld=no&tld=a%00b":   http.StatusBadRequest,
		"/asns?q=%FF":                 http.StatusBadRequest,
		"/campaigns?tag=%00":          http.StatusBadRequest,
		"/countries/%00a":             http.StatusNotFound,
		"/countries/%FF%FE/changelog": http.StatusNotFound,
		"/countries/%FF%FE/stats":     http.StatusNotFound,
		"/badge/%00.svg":              http.StatusBadRequest,
		"/livez?q=bl%C3%A5b%C3%A6r":   http.StatusOK,
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != want {
			t.Errorf("%s = %d, want %d", target, rec.Code, want)
		}
	}
}
