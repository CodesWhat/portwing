// SPDX-License-Identifier: MIT

// Captured output from portwing, standard mode, against a local stub on a unix socket (see
// the provenance note rendered under the terminal). Built from the v1.11.0 release code
// before the tag (commit a831c328) and recorded on Linux, 2026-12-25. Version placeholders
// render the recording's version, including the info reply.

export const TERM_RECORDING_VERSION = "1.11.0";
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
        s: "ed25519 g1GodYhbw7C5qSqBtzdjfwBIBqjxuLtIz10vwEujlUs= edge-host-01",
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
        s: '{"time":"2026-12-25T06:12:26.226380886Z","level":"INFO","msg":"starting portwing","version":"{{version}}","mode":"standard"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-25T06:12:26.228125109Z","level":"INFO","msg":"connected to docker","version":"29.1.3"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-25T06:12:26.228205019Z","level":"INFO","msg":"adapter selected","adapter":"drydock"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-25T06:12:26.228339546Z","level":"INFO","msg":"starting in standard mode","address":"127.0.0.1:18080"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-25T06:12:26.228413116Z","level":"INFO","msg":"ed25519 key added","key_id":"8ff7fb205f159ad1","comment":"edge-host-01"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-25T06:12:27.250892813Z","level":"INFO","msg":"host compose version","compose":"5.8.1","compose_go":"v2.17.0","tested":"v2.17.x","check":"warn"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-25T06:12:27.304900298Z","level":"INFO","msg":"compose sandbox active: Compose runs under a Landlock filesystem sandbox","mode":"auto","landlock_abi":8}',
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
        s: "> X-Portwing-Key-ID: 8ff7fb205f159ad1",
      },
      {
        k: "out",
        s: "> X-Portwing-Timestamp: 1798179148",
      },
      {
        k: "out",
        s: "> X-Portwing-Nonce: d22232d94c4127f7f9080c60bd6179ba",
      },
      {
        k: "out",
        s: "> X-Portwing-Signature: pPCzRUC_jv6SXcCWc-a_xAPuZyrRE9qWWVvgtrLixpfxixQreP9z3rgpgvyDoLdIOQFb5GbQPmZXYKZ_3cVSAQ",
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
        s: '< {"agentId":"f7c14c719ccdcc428749c70ca380fab7","agentName":"<hostname>","capabilities":["compose","exec","metrics","events","dd:request-timeout","dd:container-sync","dd:container-event","dd:logs","event-replay"],"compose":{"version":"5.8.1","composeGo":"v2.17.0","sandbox":{"mode":"auto","active":true,"abi":8}},"dockerVersion":"29.1.3","hostname":"<hostname>","mode":"standard","uptime":"880.963032ms","v3":true,"version":"{{version}}"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-25T06:12:28.186088559Z","level":"INFO","msg":"","event":"api_request","actor":"127.0.0.1","method":"GET","path":"/_portwing/info","outcome":"allowed","status":200,"duration_ms":0.832406,"role":"full","key_id":"8ff7fb205f159ad1"}',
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
        s: "> X-Portwing-Key-ID: 8ff7fb205f159ad1",
      },
      {
        k: "out",
        s: "> X-Portwing-Timestamp: 1798179148",
      },
      {
        k: "out",
        s: "> X-Portwing-Nonce: 90aac924dab52cde2856f12bccb54a40",
      },
      {
        k: "out",
        s: "> X-Portwing-Signature: Ens9cTA-8vPJXtubzVs82DaTVAZI-VV0I9l3dTjeqe4KVjBWXtr1rGdxJh4DtoZQ-gAyjIxkyBZKJ8xEHb42Bg",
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
        s: '{"time":"2026-12-25T06:12:28.493930176Z","level":"WARN","msg":"ed25519 authentication failed","ip":"127.0.0.1","reason":"invalid-signature"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-25T06:12:28.493951298Z","level":"INFO","msg":"","event":"auth_failure","actor":"127.0.0.1","method":"GET","path":"/api/containers","outcome":"denied"}',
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
        s: "> X-Portwing-Key-ID: 8ff7fb205f159ad1",
      },
      {
        k: "out",
        s: "> X-Portwing-Timestamp: 1798179148",
      },
      {
        k: "out",
        s: "> X-Portwing-Nonce: 86c095350cdcf7cde05219eda225dc1a",
      },
      {
        k: "out",
        s: "> X-Portwing-Signature: Ka_O-lox4IutEnmC4qZrBjiQR53cHvM0um7wBCXwBJnaM6hUa0jmaIwh9XwFU3ifEEE7Z6M6nOh9bxSKHfuBBA",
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
        s: '< {"agentId":"f7c14c719ccdcc428749c70ca380fab7","agentName":"<hostname>","capabilities":["compose","exec","metrics","events","dd:request-timeout","dd:container-sync","dd:container-event","dd:logs","event-replay"],"compose":{"version":"5.8.1","composeGo":"v2.17.0","sandbox":{"mode":"auto","active":true,"abi":8}},"dockerVersion":"29.1.3","hostname":"<hostname>","mode":"standard","uptime":"1.49739714s","v3":true,"version":"{{version}}"}',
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
        s: '{"time":"2026-12-25T06:12:28.802492502Z","level":"INFO","msg":"","event":"api_request","actor":"127.0.0.1","method":"GET","path":"/_portwing/info","outcome":"allowed","status":200,"duration_ms":0.635217,"role":"full","key_id":"8ff7fb205f159ad1"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-25T06:12:28.802779825Z","level":"WARN","msg":"ed25519 authentication failed","ip":"127.0.0.1","reason":"replay"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-25T06:12:28.802797242Z","level":"INFO","msg":"","event":"auth_failure","actor":"127.0.0.1","method":"GET","path":"/_portwing/info","outcome":"denied"}',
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
        s: "> X-Portwing-Key-ID: 8ff7fb205f159ad1",
      },
      {
        k: "out",
        s: "> X-Portwing-Timestamp: 1798178549",
      },
      {
        k: "out",
        s: "> X-Portwing-Nonce: faf2a14bad8e633fad77ec3d94adc960",
      },
      {
        k: "out",
        s: "> X-Portwing-Signature: LtVjZH8a5rPXBUZvy29KKWiBcJLcBQBit2PxJY7E65UT5SRX-dloTQPCFD0fFq-5kD1WP1k8mk5ypeDF6zb4DQ",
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
        s: '{"time":"2026-12-25T06:12:29.110846089Z","level":"WARN","msg":"ed25519 authentication failed","ip":"127.0.0.1","reason":"timestamp-skew"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-25T06:12:29.110867582Z","level":"INFO","msg":"","event":"auth_failure","actor":"127.0.0.1","method":"GET","path":"/_portwing/info","outcome":"denied"}',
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
        s: "> X-Portwing-Key-ID: 62a33fa2070dca3c",
      },
      {
        k: "out",
        s: "> X-Portwing-Timestamp: 1798179149",
      },
      {
        k: "out",
        s: "> X-Portwing-Nonce: 812b6c9acb9e35e0d19589def4928f51",
      },
      {
        k: "out",
        s: "> X-Portwing-Signature: RwfQEXsyEL54sZ80T5VZ3wzU0e_8vR3twr6L7Q2xbbWiZeE2HGCWOfy9-fc84ZDCB3k9ESuCizpFHiPL9G4UCg",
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
        s: '{"time":"2026-12-25T06:12:29.418785026Z","level":"WARN","msg":"ed25519 authentication failed","ip":"127.0.0.1","reason":"unknown-key"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-25T06:12:29.418808762Z","level":"INFO","msg":"","event":"auth_failure","actor":"127.0.0.1","method":"GET","path":"/_portwing/info","outcome":"denied"}',
      },
    ],
  },
];
