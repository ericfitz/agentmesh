package middleware

import "net/http"

// NoStore sets Cache-Control: no-store on every response before the next
// handler runs, so every answer carries it, the problem documents and OAuth
// errors of the chain's own refusals included (api-74). Some responses carry a
// secret once (an enrollment token, a credential, an OAuth registration or
// token), and none may be kept by a cache.
func NoStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}
