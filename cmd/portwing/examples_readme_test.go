// SPDX-License-Identifier: MIT

package main

import (
	"os"
	"strings"
	"testing"
)

// The examples walkthrough leaves the reader inside portwing-creds with the
// manifests copied beside the credential. Its edge key-generation step must
// therefore write the key into the current directory: sending the reader to a
// header that runs mkdir and cd portwing-creds again nests a second directory
// and leaves the private key one level below the manifest that reads it.
func TestExamplesReadmeEdgeKeygenWritesToCurrentDirectory(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../examples/README.md")
	if err != nil {
		t.Fatal(err)
	}
	walkthrough, _, _ := strings.Cut(string(raw), "## Full observability profile")

	var edgeBlock string
	for _, block := range strings.Split(walkthrough, "```")[1:] {
		if strings.Contains(block, "portwing keygen") {
			edgeBlock = block
			break
		}
	}
	if edgeBlock == "" {
		t.Fatal("the walkthrough has no edge key-generation command; it only points at the manifest headers, whose mkdir/cd would nest a second portwing-creds")
	}
	if !strings.Contains(edgeBlock, "> portwing_ed25519.pem") {
		t.Errorf("edge keygen block does not write ./portwing_ed25519.pem:\n%s", edgeBlock)
	}
	for _, nested := range []string{"mkdir", "cd "} {
		if strings.Contains(edgeBlock, nested) {
			t.Errorf("edge keygen block contains %q, which would leave the key outside the current directory:\n%s", nested, edgeBlock)
		}
	}
}
