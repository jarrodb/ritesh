package oidc_test

import (
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jarrodb/ritesh/server"
	"github.com/jarrodb/ritesh/server/oidc"
)

// Trust the issuers in issuers.json, and reload the file on SIGHUP.
func Example() {
	cfg, err := oidc.Load("issuers.json")
	if err != nil {
		log.Fatal(err)
	}
	auth, err := oidc.New(cfg, oidc.Options{})
	if err != nil {
		log.Fatal(err)
	}
	go func() {
		hup := make(chan os.Signal, 1)
		signal.Notify(hup, syscall.SIGHUP)
		for range hup {
			cfg, err := oidc.Load("issuers.json")
			if err == nil {
				err = auth.Update(cfg)
			}
			if err != nil {
				log.Printf("issuers.json not reloaded: %v", err)
				continue
			}
			log.Printf("trusting %v", auth.Issuers())
		}
	}()
	srv := server.New(server.Options{
		Authenticate: auth.Authenticate,
		Origins:      []string{"https://term.example.com"},
	})
	mux := http.NewServeMux()
	mux.Handle("/rite", srv)
	hs := &http.Server{Addr: ":8080", Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(hs.ListenAndServe())
}
