// Command mockbackend serves the in-memory mock of the backend contract on
// 127.0.0.1:8787 for local development of the client.
package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"botless/client/internal/mockbackend"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8787", "listen address")
	delay := flag.Duration("processing-delay", 3*time.Second, "time from finalize to ready")
	failEvery := flag.Int("fail-every", 0, "fail every Nth chunk upload with a retryable 503")
	flag.Parse()
	srv := mockbackend.New(mockbackend.Options{ProcessingDelay: *delay, FailEveryNthChunk: *failEvery})
	log.Printf("mock backend on http://%s", *addr)
	logged := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("%s %s", r.Method, r.URL.Path)
		srv.ServeHTTP(w, r)
	})
	log.Fatal((&http.Server{Addr: *addr, Handler: logged, ReadHeaderTimeout: 10 * time.Second}).ListenAndServe())
}
