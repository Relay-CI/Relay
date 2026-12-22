// bench-app is the reference workload for Station benchmarks. It reports the
// deployed version so benchmarks can prove which generation served a request.
package main

import (
	"fmt"
	"net/http"
	"os"
)

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	version := os.Getenv("APP_VERSION")
	slot := os.Getenv("SLOT")
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "ok version=%s slot=%s\n", version, slot)
	})
	_ = http.ListenAndServe(":"+port, nil)
}
