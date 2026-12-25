// SPDX-License-Identifier: MIT

package docker

import (
	"strings"
	"testing"
)

// TestValidateRequestFoldsFileKeys pins COMPOSE-FILE-CASE-DUP: validateRequest
// compares file keys with the fold the stack lock uses, so spellings that a
// case- or normalization-insensitive volume (APFS, NTFS) treats as one path
// are refused instead of the later write silently replacing the earlier one.
func TestValidateRequestFoldsFileKeys(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		req     ComposeRequest
		wantErr string
	}{
		{"ASCII case", ComposeRequest{StackName: "app", Files: map[string]string{"a.txt": "1", "A.txt": "2"}}, "resolve to the same file"},
		{"Kelvin sign", ComposeRequest{StackName: "app", Files: map[string]string{"K.txt": "1", "k.txt": "2"}}, "resolve to the same file"},
		{"Cherokee", ComposeRequest{StackName: "app", Files: map[string]string{"Ꭰ.txt": "1", "ꭰ.txt": "2"}}, "resolve to the same file"},
		{"NFC versus NFD", ComposeRequest{StackName: "app", Files: map[string]string{"é.txt": "1", "é.txt": "2"}}, "resolve to the same file"},
		{"case in a directory name", ComposeRequest{StackName: "app", Files: map[string]string{"dir/x": "1", "DIR/x": "2"}}, "resolve to the same file"},
		{"clearEnvFile versus a cased env file", ComposeRequest{StackName: "app", ClearEnvFile: true, Files: map[string]string{".ENV.drydock": "1"}}, "clearEnvFile conflicts"},
		{"envVars versus a cased env file", ComposeRequest{StackName: "app", EnvVars: map[string]string{"A": "b"}, Files: map[string]string{".ENV.drydock": "1"}}, "resolve to the same file"},
		{"file versus a cased directory", ComposeRequest{StackName: "app", Files: map[string]string{"dir": "1", "DIR/y": "2"}}, "needs it to be a directory"},
		{"env file versus a cased directory", ComposeRequest{StackName: "app", EnvVars: map[string]string{"A": "b"}, Files: map[string]string{".ENV.DRYDOCK/y": "2"}}, "needs it to be a directory"},
		{"cleared env file versus a directory", ComposeRequest{StackName: "app", ClearEnvFile: true, Files: map[string]string{".env.drydock/y": "2"}}, "needs it to be a directory"},
		{"cleared env file versus a cased directory", ComposeRequest{StackName: "app", ClearEnvFile: true, Files: map[string]string{".ENV.DRYDOCK/y": "2"}}, "needs it to be a directory"},
		{"cleared env file beside another file", ComposeRequest{StackName: "app", ClearEnvFile: true, Files: map[string]string{"a.txt": "1"}}, ""},
		{"two files in one directory", ComposeRequest{StackName: "app", Files: map[string]string{"dir/x": "1", "DIR/y": "2"}}, ""},
		{"distinct names", ComposeRequest{StackName: "app", Files: map[string]string{"a.txt": "1", "b.txt": "2"}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cm, _ := stackFileRelFixture(t)
			_, err := cm.validateRequest(tt.req)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateRequest: %v, want accepted", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateRequest = %v, want an error containing %q", err, tt.wantErr)
			}
		})
	}
}
