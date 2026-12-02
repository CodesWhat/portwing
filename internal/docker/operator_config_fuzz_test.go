// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// FuzzParseOperatorConfig feeds arbitrary bytes to the parser for the
// operator's Docker config.json, which Portwing copies into every request that
// carries registry credentials. It may not panic, must give the same answer
// every time, and a config it accepts must render back to valid JSON that parses
// to the same config and renders to the same bytes. marshal panics by design on
// a value that did not come from a JSON decoder, so this also holds the parser
// to that invariant.
func FuzzParseOperatorConfig(f *testing.F) {
	f.Add([]byte(`{}`))
	f.Add([]byte(`null`))
	f.Add([]byte(``))
	f.Add([]byte(`[]`))
	f.Add([]byte(`{"auths":{"ghcr.io":{"auth":"dTpw"}},"credsStore":"desktop","credHelpers":{"gcr.io":"gcloud"},"currentContext":"default"}`))
	f.Add([]byte(`{"Auths":{"a":{}},"AUTHS":{"b":{}},"CREDHELPERS":{"x":"y"},"credhelpers":{"x":"z"}}`))
	f.Add([]byte(`{"auths":null,"credHelpers":null,"credsStore":null}`))
	f.Add([]byte(`{"auths":[],"credsStore":5}`))
	f.Add([]byte(`{"credsStore":"a","CredsStore":"b","credsStore":null}`))
	f.Add([]byte(`{"proxies":{"default":{"httpProxy":"http://p"}},"x":"<&>","y":"\u00e9\ud800"}`))
	f.Add([]byte("{\"a\":\"\xff\xfe\"}"))
	f.Add([]byte(`{} {}`))
	f.Add([]byte(`null null`))
	f.Add([]byte(`{"a":1,`))
	f.Add([]byte("\x00"))
	f.Add([]byte(`{"` + strings.Repeat("k", 4096) + `":{"` + strings.Repeat("v", 4096) + `":[]}}`))

	f.Fuzz(func(t *testing.T, raw []byte) {
		op, err := parseOperatorConfig(raw)
		again, againErr := parseOperatorConfig(raw)
		if (err == nil) != (againErr == nil) {
			t.Fatalf("parseOperatorConfig is not deterministic on %q: %v then %v", raw, err, againErr)
		}
		if err != nil {
			return
		}
		if !reflect.DeepEqual(op, again) {
			t.Fatalf("parseOperatorConfig is not deterministic on %q", raw)
		}
		if op.passthrough == nil || op.auths == nil || op.credHelpers == nil {
			t.Fatalf("parseOperatorConfig(%q) left a nil map: %+v", raw, op)
		}

		rendered := op.marshal()
		if !json.Valid(rendered) {
			t.Fatalf("marshal produced invalid JSON for %q: %s", raw, rendered)
		}
		reparsed, err := parseOperatorConfig(rendered)
		if err != nil {
			t.Fatalf("marshal output for %q does not parse: %v\n%s", raw, err, rendered)
		}
		if !bytes.Equal(reparsed.marshal(), rendered) {
			t.Fatalf("marshal is not a fixed point for %q:\n first: %s\nsecond: %s", raw, rendered, reparsed.marshal())
		}
	})
}
