// Command htc-llm-fake-engine stands in for an inference server where there is no
// GPU.
package main

import (
	"flag"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/fakeengine"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8000", "address")
	prefill := flag.Float64("prefill", 5000, "prompt tokens per second")
	decode := flag.Float64("decode", 200, "output tokens per second, all requests together")
	slots := flag.Int("slots", 4, "requests at once")
	load := flag.Duration("load", time.Second, "time until ready")
	flag.Parse()
	e := &fakeengine.Engine{PrefillTPS: *prefill, DecodeTPS: *decode, Slots: *slots,
		Key: os.Getenv("VLLM_API_KEY"), ReadyAt: time.Now().Add(*load)}
	s := &http.Server{Addr: *listen, Handler: e, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(s.ListenAndServe())
}
