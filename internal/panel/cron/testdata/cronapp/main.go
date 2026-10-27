// Command cronapp is the test app of the Cron dind test (cron_docker_test.go): a static binary in
// a scratch image. "serve" answers on $PORT and verifies Berth-Signature with
// $BERTH_SIGNING_SECRET on /cron (GET /calls reports the counts); "print-env K" prints K=value;
// "sleep N" sleeps N seconds; "exit N" exits with N.
package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		os.Exit(2)
	}
	switch os.Args[1] {
	case "serve":
		serve()
	case "print-env":
		fmt.Printf("%s=%s\n", os.Args[2], os.Getenv(os.Args[2]))
	case "sleep":
		n, _ := strconv.Atoi(os.Args[2])
		fmt.Println("sleeping", n)
		time.Sleep(time.Duration(n) * time.Second)
	case "mark-and-sleep":
		client := &http.Client{Timeout: 10 * time.Second}
		res, err := client.Post(os.Args[2], "text/plain", strings.NewReader("once"))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			os.Exit(4)
		}
		fmt.Println("effect recorded")
		n, _ := strconv.Atoi(os.Args[3])
		time.Sleep(time.Duration(n) * time.Second)
	case "exit":
		n, _ := strconv.Atoi(os.Args[2])
		fmt.Println("exiting with", n)
		os.Exit(n)
	}
}

func serve() {
	var mu sync.Mutex
	calls := map[string]int{}
	effects := map[string]int{}
	var last map[string]any
	secret := os.Getenv("BERTH_SIGNING_SECRET")
	http.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok") })
	http.HandleFunc("/cron", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		ts, v1, _ := strings.Cut(strings.TrimPrefix(r.Header.Get("Berth-Signature"), "t="), ",v1=")
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(ts + "."))
		mac.Write(body)
		t, _ := strconv.ParseInt(ts, 10, 64)
		ok := secret != "" && hmac.Equal([]byte(hex.EncodeToString(mac.Sum(nil))), []byte(v1)) && time.Since(time.Unix(t, 0)).Abs() < 5*time.Minute
		mu.Lock()
		if ok {
			calls["verified"]++
			last = map[string]any{"job": r.Header.Get("Berth-Cron"), "source": r.Header.Get("Berth-Source"), "body": json.RawMessage(nonEmpty(body))}
		} else {
			calls["rejected"]++
		}
		mu.Unlock()
		if !ok {
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, "done")
	})
	http.HandleFunc("/calls", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"verified": calls["verified"], "rejected": calls["rejected"], "last": last})
	})
	http.HandleFunc("/effects", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost {
			effects[r.URL.Query().Get("key")]++
		}
		_ = json.NewEncoder(w).Encode(effects)
	})
	_ = http.ListenAndServe(":"+os.Getenv("PORT"), nil)
}

func nonEmpty(b []byte) []byte {
	if len(b) == 0 {
		return []byte("null")
	}
	return b
}
