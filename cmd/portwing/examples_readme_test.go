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
	// keygen writes both lines to stdout, so the redirect leaves the public line
	// inside the private file. The walkthrough has to print it with -pub-from
	// before chown makes the file unreadable, and say it is the one to register.
	pub := strings.Index(edgeBlock, "portwing keygen -pub-from portwing_ed25519.pem")
	chown := strings.Index(edgeBlock, "chown")
	if pub < 0 {
		t.Errorf("edge keygen block never prints the public line with keygen -pub-from:\n%s", edgeBlock)
	} else if chown >= 0 && pub > chown {
		t.Errorf("edge keygen block prints the public line after chown, when the file is no longer readable:\n%s", edgeBlock)
	}
	if !strings.Contains(walkthrough, "is the key to register") {
		t.Error("the walkthrough does not say the printed public line is the key to register")
	}
	for _, nested := range []string{"mkdir", "cd "} {
		if strings.Contains(edgeBlock, nested) {
			t.Errorf("edge keygen block contains %q, which would leave the key outside the current directory:\n%s", nested, edgeBlock)
		}
	}
}
