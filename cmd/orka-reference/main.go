package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"time"
	"unicode/utf8"

	kjson "sigs.k8s.io/json"

	"github.com/orka-agents/orka/internal/retrieval"
)

const bundleLimit = 2 << 20

var audienceName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}$`)

func main() {
	file := flag.String("bundle", "", "File containing the reviewed JSON bundle")
	pin := flag.String("sha256", "", "Expected SHA-256 of the exact bundle bytes")
	audience := flag.String("audience", "", "Expected audience for an approved wiki snapshot")
	flag.Parse()
	if err := serve(*file, *pin, *audience); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func serve(file, pin, audience string) error {
	f, err := os.Open(file)
	if err != nil {
		return errors.New("cannot open reference bundle")
	}
	handler, err := loadBundle(f, pin, audience)
	_ = f.Close()
	if err != nil {
		return err
	}
	server := http.Server{
		Addr: "127.0.0.1:8123", Handler: handler, ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	return server.ListenAndServe()
}

func loadBundle(r io.Reader, pin, audience string) (http.Handler, error) {
	raw, err := io.ReadAll(io.LimitReader(r, bundleLimit+1))
	if err != nil || len(raw) > bundleLimit || !utf8.Valid(raw) {
		return nil, errors.New("invalid reference bundle")
	}
	sum := sha256.Sum256(raw)
	if pin != hex.EncodeToString(sum[:]) {
		return nil, errors.New("reference bundle does not match the approved digest")
	}
	var bundle struct {
		Audience  json.RawMessage      `json:"audience"`
		Revision  string               `json:"revision"`
		Documents []retrieval.Document `json:"documents"`
	}
	violations, err := kjson.UnmarshalStrict(raw, &bundle)
	if err != nil || len(violations) != 0 {
		return nil, errors.New("invalid reference bundle JSON")
	}
	if bundle.Audience != nil || audience != "" {
		var declared string
		if !audienceName.MatchString(audience) || json.Unmarshal(bundle.Audience, &declared) != nil || declared != audience {
			return nil, errors.New("reference bundle does not match the configured audience")
		}
	}
	return retrieval.NewHandler(bundle.Revision, bundle.Documents)
}
