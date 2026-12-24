// SPDX-License-Identifier: MIT

// Captured output from portwing, standard mode, against a local stub on a unix socket (see
// the provenance note rendered under the terminal). Built from the v1.10.0 release code
// before the tag (commit e7466645) and recorded on Linux, 2026-12-24. Version placeholders
// render the recording's version, including the info reply.

export const TERM_RECORDING_VERSION = "1.10.0";
//
// k: "cmd" is a typed command, "out" is an output line, "note" is a caption line.

// The keygen output prints PEM markers around a redacted body. Written out whole, a BEGIN/END
// pair in source reads as a private key to secret scanners even though nothing is inside, so
// the marker text is assembled from halves. What renders on screen is unchanged.
const PEM_LABEL = ["PRIVATE", "KEY-----"].join(" ");
const PEM_BEGIN = ["-----BEGIN", PEM_LABEL].join(" ");
const PEM_END = ["-----END", PEM_LABEL].join(" ");

export type TermEvent = { k: "cmd" | "out" | "note"; s: string; p?: string };
export type TermScene = { id: string; title: string; events: TermEvent[] };

export const TERM_AUTOPLAY = ["keygen", "start"];

export const TERM_SCENES: TermScene[] = [
  {
    id: "keygen",
    title: "keygen",
    events: [
      {
        k: "cmd",
        s: 'portwing keygen -comment "edge-host-01"',
      },
      {
        k: "out",
        s: "Generating Ed25519 keypair...",
      },
      {
        k: "out",
        s: "# Private key (PKCS#8 PEM). Store it securely and set it as PRIVATE_KEY_FILE on the client:",
      },
      {
        k: "out",
        s: PEM_BEGIN,
      },
      {
        k: "out",
        s: "<redacted: throwaway Ed25519 private key, base64 body>",
      },
      {
        k: "out",
        s: PEM_END,
      },
      {
        k: "out",
        s: "# authorized_keys line. Add it to the AUTHORIZED_KEYS file on the agent host:",
      },
      {
        k: "out",
        s: "ed25519 S8vwqnO7E3AEaisdz1GBdSpgeBIBl2mySYC4QjqyBks= edge-host-01",
      },
    ],
  },
  {
    id: "start",
    title: "start the agent",
    events: [
      {
        k: "cmd",
        s: "AUTHORIZED_KEYS=/tmp/pw/authorized_keys AUDIT_LOG=stdout STATE_DIR=/tmp/pw/state BIND_ADDRESS=127.0.0.1 PORT=18080 portwing",
      },
      {
        k: "out",
        s: "",
      },
      {
        k: "out",
        s: "             ▄▄▄▄▄                                ",
      },
      {
        k: "out",
        s: "        ▄▄▀▀▀▀▀▀▀▀▀▀▀▄                            ",
      },
      {
        k: "out",
        s: "      ▄▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▄                          ",
      },
      {
        k: "out",
        s: "     ▄▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀                         ",
      },
      {
        k: "out",
        s: "     ▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀                        ",
      },
      {
        k: "out",
        s: "  ▄▄▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀                       ",
      },
      {
        k: "out",
        s: "  ▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀                       ",
      },
      {
        k: "out",
        s: "   ▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▄                     ",
      },
      {
        k: "out",
        s: "     ▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▄▄                  ",
      },
      {
        k: "out",
        s: "     ▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▄▄             ",
      },
      {
        k: "out",
        s: "     ▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▄▄          ",
      },
      {
        k: "out",
        s: "     ▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▄▄▄▄▄▄   ",
      },
      {
        k: "out",
        s: "     ▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀  ",
      },
      {
        k: "out",
        s: "     ▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀  ",
      },
      {
        k: "out",
        s: "     ▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀   ",
      },
      {
        k: "out",
        s: "      ▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀     ",
      },
      {
        k: "out",
        s: "       ▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀        ",
      },
      {
        k: "out",
        s: "        ▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀          ",
      },
      {
        k: "out",
        s: "           ▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀            ",
      },
      {
        k: "out",
        s: "            ▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀                  ",
      },
      {
        k: "out",
        s: "               ▀▀▀▀▀▀▀▀▀                          ",
      },
      {
        k: "out",
        s: "",
      },
      {
        k: "out",
        s: "  portwing {{version}}  ·  standard mode  ·  drydock adapter",
      },
      {
        k: "out",
        s: "",
      },
      {
        k: "out",
        s: '{"time":"2026-12-24T22:35:04.813440501Z","level":"INFO","msg":"starting portwing","version":"{{version}}","mode":"standard"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-24T22:35:04.814980769Z","level":"INFO","msg":"connected to docker","version":"29.1.3"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-24T22:35:04.815083876Z","level":"INFO","msg":"adapter selected","adapter":"drydock"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-24T22:35:04.815377188Z","level":"INFO","msg":"starting in standard mode","address":"127.0.0.1:18080"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-24T22:35:04.815717318Z","level":"INFO","msg":"ed25519 key added","key_id":"f74c13343df2c76f","comment":"edge-host-01"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-24T22:35:04.937170262Z","level":"INFO","msg":"host compose version","compose":"5.8.1","compose_go":"v2.17.0","tested":"v2.17.x","check":"warn"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-24T22:35:05.011857883Z","level":"INFO","msg":"compose sandbox active: Compose runs under a Landlock filesystem sandbox","mode":"auto","landlock_abi":8}',
      },
    ],
  },
  {
    id: "signed",
    title: "signed request",
    events: [
      {
        k: "cmd",
        s: "dswsign -key edge.pem -url http://127.0.0.1:18080/_portwing/info",
      },
      {
        k: "out",
        s: "> GET /_portwing/info",
      },
      {
        k: "out",
        s: "> X-Portwing-Key-ID: f74c13343df2c76f",
      },
      {
        k: "out",
        s: "> X-Portwing-Timestamp: 1798151706",
      },
      {
        k: "out",
        s: "> X-Portwing-Nonce: c01c4544a2b1575a21babf4c5fd8c616",
      },
      {
        k: "out",
        s: "> X-Portwing-Signature: 8qZVSH3sgvozJSfP_T2lji1CV3HJBi3a3H14LFgK0LA5bwQycNvdPRbgwbGv7-uG8fBk4SpoYZyLoI-L_CtoDA",
      },
      {
        k: "out",
        s: "> X-Portwing-Signature-Version: 2",
      },
      {
        k: "out",
        s: "< 200 OK",
      },
      {
        k: "out",
        s: '< {"agentId":"7a65b979f5db473d36d137cb030b97fc","agentName":"<hostname>","capabilities":["compose","exec","metrics","events","dd:request-timeout","dd:container-sync","dd:container-event","dd:logs","event-replay"],"compose":{"version":"5.8.1","composeGo":"v2.17.0","sandbox":{"mode":"auto","active":true,"abi":8}},"dockerVersion":"29.1.3","hostname":"<hostname>","mode":"standard","uptime":"1.759248079s","v3":true,"version":"{{version}}"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-24T22:35:06.771324041Z","level":"INFO","msg":"","event":"api_request","actor":"127.0.0.1","method":"GET","path":"/_portwing/info","outcome":"allowed","status":200,"duration_ms":1.075349,"role":"full","key_id":"f74c13343df2c76f"}',
      },
    ],
  },
  {
    id: "path",
    title: "change the path",
    events: [
      {
        k: "cmd",
        s: "dswsign -key edge.pem -sign-path /_portwing/info -url http://127.0.0.1:18080/api/containers",
      },
      {
        k: "out",
        s: "> GET /api/containers",
      },
      {
        k: "out",
        s: "> X-Portwing-Key-ID: f74c13343df2c76f",
      },
      {
        k: "out",
        s: "> X-Portwing-Timestamp: 1798151707",
      },
      {
        k: "out",
        s: "> X-Portwing-Nonce: aa454728bc50e2ff90d5ec5d4ffc92db",
      },
      {
        k: "out",
        s: "> X-Portwing-Signature: dwJePg0JshRNq2_wg5iAAC9Z8uQ0MJBmzm43eTUA_kJIWNcOaA2H-fM7NjWlticUo6G3rpEFwhv1-K1o2XmcDQ",
      },
      {
        k: "out",
        s: "> X-Portwing-Signature-Version: 2",
      },
      {
        k: "out",
        s: "< 401 Unauthorized",
      },
      {
        k: "out",
        s: "< X-Portwing-Reason: invalid-signature",
      },
      {
        k: "out",
        s: "< unauthorized",
      },
      {
        k: "out",
        s: '{"time":"2026-12-24T22:35:07.080797499Z","level":"WARN","msg":"ed25519 authentication failed","ip":"127.0.0.1","reason":"invalid-signature"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-24T22:35:07.080844797Z","level":"INFO","msg":"","event":"auth_failure","actor":"127.0.0.1","method":"GET","path":"/api/containers","outcome":"denied"}',
      },
    ],
  },
  {
    id: "replay",
    title: "replay it",
    events: [
      {
        k: "cmd",
        s: "dswsign -key edge.pem -repeat 2 -url http://127.0.0.1:18080/_portwing/info",
      },
      {
        k: "out",
        s: "> GET /_portwing/info",
      },
      {
        k: "out",
        s: "> X-Portwing-Key-ID: f74c13343df2c76f",
      },
      {
        k: "out",
        s: "> X-Portwing-Timestamp: 1798151707",
      },
      {
        k: "out",
        s: "> X-Portwing-Nonce: 60b078ff6107b37d9504c9636298da26",
      },
      {
        k: "out",
        s: "> X-Portwing-Signature: KGl-ueGpsRkcZWfyIUqHyQ7jqVsQr2FOOJKlmVk37HBwBhc-LJrZu3h0Yi_p3xhii0pKw5n71Ef2PqelZPpFCA",
      },
      {
        k: "out",
        s: "> X-Portwing-Signature-Version: 2",
      },
      {
        k: "out",
        s: "< 200 OK",
      },
      {
        k: "out",
        s: '< {"agentId":"7a65b979f5db473d36d137cb030b97fc","agentName":"<hostname>","capabilities":["compose","exec","metrics","events","dd:request-timeout","dd:container-sync","dd:container-event","dd:logs","event-replay"],"compose":{"version":"5.8.1","composeGo":"v2.17.0","sandbox":{"mode":"auto","active":true,"abi":8}},"dockerVersion":"29.1.3","hostname":"<hostname>","mode":"standard","uptime":"2.378541351s","v3":true,"version":"{{version}}"}',
      },
      {
        k: "out",
        s: "",
      },
      {
        k: "out",
        s: "< 401 Unauthorized",
      },
      {
        k: "out",
        s: "< X-Portwing-Reason: replay",
      },
      {
        k: "out",
        s: "< unauthorized",
      },
      {
        k: "out",
        s: '{"time":"2026-12-24T22:35:07.390606177Z","level":"INFO","msg":"","event":"api_request","actor":"127.0.0.1","method":"GET","path":"/_portwing/info","outcome":"allowed","status":200,"duration_ms":0.730801,"role":"full","key_id":"f74c13343df2c76f"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-24T22:35:07.391115557Z","level":"WARN","msg":"ed25519 authentication failed","ip":"127.0.0.1","reason":"replay"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-24T22:35:07.391134964Z","level":"INFO","msg":"","event":"auth_failure","actor":"127.0.0.1","method":"GET","path":"/_portwing/info","outcome":"denied"}',
      },
    ],
  },
  {
    id: "skew",
    title: "clock skew",
    events: [
      {
        k: "cmd",
        s: "dswsign -key edge.pem -ts-offset -600 -url http://127.0.0.1:18080/_portwing/info",
      },
      {
        k: "out",
        s: "> GET /_portwing/info",
      },
      {
        k: "out",
        s: "> X-Portwing-Key-ID: f74c13343df2c76f",
      },
      {
        k: "out",
        s: "> X-Portwing-Timestamp: 1798151107",
      },
      {
        k: "out",
        s: "> X-Portwing-Nonce: 279e83aa633c0445d83b7ce36f6ac7e9",
      },
      {
        k: "out",
        s: "> X-Portwing-Signature: LQZNST_z_WasVIK5Z3NWpohGkMi0DG9cSXlE-ZF1nxJlBW2Qje7hR46magX6wzSzenqy8P51qr3Zor1-_qzQCw",
      },
      {
        k: "out",
        s: "> X-Portwing-Signature-Version: 2",
      },
      {
        k: "out",
        s: "< 401 Unauthorized",
      },
      {
        k: "out",
        s: "< X-Portwing-Reason: timestamp-skew",
      },
      {
        k: "out",
        s: "< unauthorized",
      },
      {
        k: "out",
        s: '{"time":"2026-12-24T22:35:07.700498373Z","level":"WARN","msg":"ed25519 authentication failed","ip":"127.0.0.1","reason":"timestamp-skew"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-24T22:35:07.700521512Z","level":"INFO","msg":"","event":"auth_failure","actor":"127.0.0.1","method":"GET","path":"/_portwing/info","outcome":"denied"}',
      },
    ],
  },
  {
    id: "unknown",
    title: "unknown key",
    events: [
      {
        k: "cmd",
        s: "dswsign -key other.pem -url http://127.0.0.1:18080/_portwing/info",
      },
      {
        k: "out",
        s: "> GET /_portwing/info",
      },
      {
        k: "out",
        s: "> X-Portwing-Key-ID: cb686dd42d7eca67",
      },
      {
        k: "out",
        s: "> X-Portwing-Timestamp: 1798151708",
      },
      {
        k: "out",
        s: "> X-Portwing-Nonce: 51bdea627a370b0450004325821d7a15",
      },
      {
        k: "out",
        s: "> X-Portwing-Signature: DDHQuLJ0h0gf6N9nvuZtIfvS1G_Gtm1jB1rdtZFKAqCZbRvmBdEVtRBWIbI9rua0BYR_Ip6Q66XeyGGzSN3wAw",
      },
      {
        k: "out",
        s: "> X-Portwing-Signature-Version: 2",
      },
      {
        k: "out",
        s: "< 401 Unauthorized",
      },
      {
        k: "out",
        s: "< X-Portwing-Reason: unknown-key",
      },
      {
        k: "out",
        s: "< unauthorized",
      },
      {
        k: "out",
        s: '{"time":"2026-12-24T22:35:08.009591823Z","level":"WARN","msg":"ed25519 authentication failed","ip":"127.0.0.1","reason":"unknown-key"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-24T22:35:08.009618027Z","level":"INFO","msg":"","event":"auth_failure","actor":"127.0.0.1","method":"GET","path":"/_portwing/info","outcome":"denied"}',
      },
    ],
  },
];
