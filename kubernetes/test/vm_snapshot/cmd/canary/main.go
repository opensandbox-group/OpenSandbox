// Canary is a disposable VM workload, never a production checkpoint adapter.
// Its random nonce stays in process memory; only the counter is written to disk.
package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type observation struct {
	Nonce          string `json:"nonce"`
	Counter        uint64 `json:"counter"`
	JournalCounter uint64 `json:"journalCounter"`
	Hostname       string `json:"hostname"`
	PID            int    `json:"pid"`
}

type canary struct {
	mu      sync.Mutex
	nonce   string
	counter uint64
	journal string
}

func newCanary(journal string) (*canary, error) {
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	return &canary{nonce: hex.EncodeToString(nonce[:]), journal: journal}, nil
}

func (s *canary) advance() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.OpenFile(s.journal, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "%d\n", s.counter+1)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	s.counter++
	return nil
}

func (s *canary) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	disk, err := os.ReadFile(s.journal)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(disk)), 10, 64)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	hostname, _ := os.Hostname()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(observation{s.nonce, s.counter, n, hostname, os.Getpid()})
}

func main() {
	journal := flag.String("journal", "/tmp/osb-vm-journal", "counter-only durable journal")
	listen := flag.String("listen", ":18080", "canary HTTP address")
	query := flag.String("query", "", "GET this URL and exit")
	flag.Parse()
	if *query != "" {
		client := &http.Client{Timeout: 5 * time.Second}
		r, err := client.Get(*query)
		if err != nil {
			log.Fatal(err)
		}
		defer r.Body.Close()
		_, _ = io.Copy(os.Stdout, r.Body)
		if r.StatusCode != 200 {
			os.Exit(1)
		}
		return
	}
	s, err := newCanary(*journal)
	if err != nil {
		log.Fatal(err)
	}
	if err := s.advance(); err != nil {
		log.Fatal(err)
	}
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for range ticker.C {
			if err := s.advance(); err != nil {
				log.Fatal(err)
			}
		}
	}()
	log.Fatal(http.ListenAndServe(*listen, s))
}
