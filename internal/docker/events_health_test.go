// SPDX-License-Identifier: MIT

package docker

import (
	"encoding/json"
	"testing"
)

func TestDockerEventHealth(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, wire, want string
		ok               bool
	}{
		{"docker healthy", `{"Action":"health_status: healthy"}`, "healthy", true},
		{"docker unhealthy", `{"Action":"health_status: unhealthy"}`, "unhealthy", true},
		{"podman", `{"Action":"health_status","HealthStatus":"unhealthy"}`, "unhealthy", true},
		{"podman starting", `{"Action":"health_status","HealthStatus":"starting"}`, "starting", true},
		{"no value", `{"Action":"health_status"}`, "", true},
		{"unknown value", `{"Action":"health_status: wobbly"}`, "", true},
		{"other suffix", `{"Action":"health_statusx"}`, "", false},
		{"other action", `{"Action":"start","HealthStatus":"healthy"}`, "", false},
	}
	for _, tc := range tests {
		var event DockerEvent
		if err := json.Unmarshal([]byte(tc.wire), &event); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got, ok := event.Health(); got != tc.want || ok != tc.ok {
			t.Errorf("%s: Health() = %q, %v, want %q, %v", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}
