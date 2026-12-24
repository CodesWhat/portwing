// SPDX-License-Identifier: MIT

package sandbox

import (
	"encoding/json"
	"fmt"
	"testing"
)

// benchPolicy is a policy of the size a Compose run gets.
func benchPolicy() Policy {
	var pol Policy
	for i := range 24 {
		pol.ReadExec = append(pol.ReadExec, fmt.Sprintf("/usr/lib/x86_64-linux-gnu/libexample%02d.so.1", i))
	}
	pol.ReadExec = append(pol.ReadExec, "/usr/local/bin/docker", "/usr/libexec/docker/cli-plugins/docker-compose", "/usr/libexec/docker/cli-plugins/docker-buildx")
	pol.Read = []string{"/etc/ssl/certs", "/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf", "/etc/localtime", "/usr/share/zoneinfo", "/etc/ld.so.cache"}
	pol.ReadWrite = []string{"/dev/null", "/tmp/portwing-compose/op-123456789"}
	pol.ReadWriteFDs = []int{4}
	pol.UnixSockets = []string{"/var/run/docker.sock"}
	pol.StatusFD = 5
	return pol
}

// BenchmarkPolicyValidate is the path and descriptor check every policy gets
// before the launcher restricts itself. The Landlock calls themselves
// (restrictThread) are Linux-only. Only BenchmarkComposeExecSpawn in cmd/portwing
// covers them, as part of a whole launcher run.
func BenchmarkPolicyValidate(b *testing.B) {
	pol := benchPolicy()
	b.ReportAllocs()
	for b.Loop() {
		if err := pol.validate(); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkPolicyJSON is the policy's round trip through the pipe the agent and
// the launcher share.
func BenchmarkPolicyJSON(b *testing.B) {
	pol := benchPolicy()
	data, err := json.Marshal(pol)
	if err != nil {
		b.Fatal(err)
	}
	b.Run("encode", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := json.Marshal(pol); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("decode", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var p Policy
			if err := json.Unmarshal(data, &p); err != nil {
				b.Fatal(err)
			}
		}
	})
}
