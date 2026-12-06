package edge

import "testing"

func TestControllerWebSocketURLSchemeCase(t *testing.T) {
	cases := []struct {
		name, base, want string
	}{
		{"ws", "ws://host:1", "ws://host:1/api/portwing/ws"},
		{"WS", "WS://host:1", "ws://host:1/api/portwing/ws"},
		{"Ws", "Ws://host:1", "ws://host:1/api/portwing/ws"},
		{"wss", "wss://host/x", "wss://host/x/api/portwing/ws"},
		{"WSS", "WSS://host/x", "wss://host/x/api/portwing/ws"},
		{"Wss", "Wss://host", "wss://host/api/portwing/ws"},
		{"http", "http://host", "ws://host/api/portwing/ws"},
		{"HTTP", "HTTP://host", "ws://host/api/portwing/ws"},
		{"https", "https://host", "wss://host/api/portwing/ws"},
		{"HTTPS", "HTTPS://host", "wss://host/api/portwing/ws"},
		{"unsupported left alone", "FTP://host", "FTP://host/api/portwing/ws"},
		{"no scheme left alone", "host", "host/api/portwing/ws"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := controllerWebSocketURL(tc.base); got != tc.want {
				t.Fatalf("controllerWebSocketURL(%q) = %q, want %q", tc.base, got, tc.want)
			}
		})
	}
}
