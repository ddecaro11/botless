// Command catalog signs the model catalogue shipped with the client.
//
//	go run ./cmd/catalog keygen            # once: new key, printed for your secrets
//	CATALOG_KEY=… go run ./cmd/catalog sign  # after every change to catalog.json
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

const dir = "internal/ondevice/"

func main() {
	if len(os.Args) != 2 {
		fail("usage: catalog keygen|sign")
	}
	switch os.Args[1] {
	case "keygen":
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		check(err)
		check(os.WriteFile(dir+"catalog.pub", []byte(base64.StdEncoding.EncodeToString(pub)+"\n"), 0o644))
		fmt.Println("CATALOG_KEY=" + base64.StdEncoding.EncodeToString(key.Seed()))
	case "sign":
		seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(os.Getenv("CATALOG_KEY")))
		if err != nil || len(seed) != ed25519.SeedSize {
			fail("CATALOG_KEY is missing or malformed")
		}
		body, err := os.ReadFile(dir + "catalog.json")
		check(err)
		if !json.Valid(body) {
			fail("catalog.json is not valid JSON")
		}
		key := ed25519.NewKeyFromSeed(seed)
		pub := base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey))
		if have, _ := os.ReadFile(dir + "catalog.pub"); strings.TrimSpace(string(have)) != pub {
			fail("this key does not match catalog.pub")
		}
		check(os.WriteFile(dir+"catalog.sig", []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(key, body))+"\n"), 0o644))
	default:
		fail("usage: catalog keygen|sign")
	}
}

func check(err error) {
	if err != nil {
		fail(err.Error())
	}
}

func fail(msg string) {
	fmt.Fprintln(os.Stderr, msg)
	os.Exit(1)
}
