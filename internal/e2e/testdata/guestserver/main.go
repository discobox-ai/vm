// Command guestserver is the server that internal/e2e and machinetest run in
// a guest as its service: it listens where the guest's service file says
// (guest.ListenService) and answers every request with its argument, or with
// a greeting when it has none.
package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/discobox-ai/vm/pkg/guest"
)

// Greeting is what every request is answered with no argument given.
const Greeting = "hello from the service"

func main() {
	answer := Greeting
	if len(os.Args) > 1 {
		answer = os.Args[1]
	}
	l, err := guest.ListenService()
	if err != nil {
		log.Fatal(err)
	}
	server := &http.Server{
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, answer) }),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Fatal(server.Serve(l))
}
