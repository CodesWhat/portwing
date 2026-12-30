// SPDX-License-Identifier: MIT

// Captured output from portwing, standard mode, against a local stub on a unix socket (see
// the provenance note rendered under the terminal). Built from the v1.12.0 release code
// before the tag (commit 699b9a2e) and recorded on Linux, 2026-12-28. Version placeholders
// render the recording's version, including the info reply.

export const TERM_RECORDING_VERSION = "1.12.0";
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
        s: "ed25519 jTlaY7N5xzD6tRQkPUj3gvnxBNGu5iw5WWiVCJdWukM= edge-host-01",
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
        s: '{"time":"2026-12-28T21:15:03.540108601Z","level":"INFO","msg":"starting portwing","version":"{{version}}","mode":"standard"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-28T21:15:03.541171159Z","level":"INFO","msg":"connected to docker","version":"29.1.3"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-28T21:15:03.541444351Z","level":"INFO","msg":"adapter selected","adapter":"drydock"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-28T21:15:03.541619871Z","level":"INFO","msg":"starting in standard mode","address":"127.0.0.1:18080"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-28T21:15:03.541706552Z","level":"INFO","msg":"ed25519 key added","key_id":"dba8b2e2c03c2da5","comment":"edge-host-01"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-28T21:15:03.618266566Z","level":"INFO","msg":"host compose version","compose":"5.8.1","compose_go":"v2.17.0","tested":"v2.17.x","check":"warn"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-28T21:15:03.767363832Z","level":"INFO","msg":"compose sandbox active: Compose runs under a Landlock filesystem sandbox","mode":"auto","landlock_abi":8}',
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
        s: "> X-Portwing-Key-ID: dba8b2e2c03c2da5",
      },
      {
        k: "out",
        s: "> X-Portwing-Timestamp: 1798492505",
      },
      {
        k: "out",
        s: "> X-Portwing-Nonce: 6be2de2b74c4bff6777503a3b53e492d",
      },
      {
        k: "out",
        s: "> X-Portwing-Signature: Nk_qhgT_ZLn5lceYuBfG6oKzhO14PSTalag3E4Q-AJByAKjLFeqd1yh6_EF1LtPq8Tg9yKEvtD--o6-zJ3lyDg",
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
        s: '< {"agentId":"dcd43579ae65fdd9f7cda0c6c2727171","agentName":"<hostname>","capabilities":["compose","exec","metrics","events","dd:request-timeout","dd:container-sync","dd:container-event","dd:logs","event-replay"],"compose":{"version":"5.8.1","composeGo":"v2.17.0","sandbox":{"mode":"auto","active":true,"abi":8}},"dockerVersion":"29.1.3","hostname":"<hostname>","mode":"standard","uptime":"1.730174677s","v3":true,"version":"{{version}}"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-28T21:15:05.497756017Z","level":"INFO","msg":"","event":"api_request","actor":"127.0.0.1","method":"GET","path":"/_portwing/info","outcome":"allowed","status":200,"duration_ms":0.819151,"role":"full","key_id":"dba8b2e2c03c2da5"}',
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
        s: "> X-Portwing-Key-ID: dba8b2e2c03c2da5",
      },
      {
        k: "out",
        s: "> X-Portwing-Timestamp: 1798492505",
      },
      {
        k: "out",
        s: "> X-Portwing-Nonce: dc947a4d6354b4a408286e6b0bdc5fcc",
      },
      {
        k: "out",
        s: "> X-Portwing-Signature: X6JRJXHoLf1xxSLBMd0TiW79PQeJQgoI-WpZkgAGxBJaFZqW3akVKmKGBjQPQ5U420hgVWrDuxC_Ngt5Q5vADw",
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
        s: '{"time":"2026-12-28T21:15:05.804907662Z","level":"WARN","msg":"ed25519 authentication failed","ip":"127.0.0.1","reason":"invalid-signature"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-28T21:15:05.804925659Z","level":"INFO","msg":"","event":"auth_failure","actor":"127.0.0.1","method":"GET","path":"/api/containers","outcome":"denied"}',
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
        s: "> X-Portwing-Key-ID: dba8b2e2c03c2da5",
      },
      {
        k: "out",
        s: "> X-Portwing-Timestamp: 1798492506",
      },
      {
        k: "out",
        s: "> X-Portwing-Nonce: 2c1a3f902ae57e57c124eb3b281f6cd6",
      },
      {
        k: "out",
        s: "> X-Portwing-Signature: iNVh_HowGJoMOGzrgjVfFI9Vy4GzM8a7G7WFld1PAqjB7DN7wOtWi1CLB-sE4eUdjla2YlPOBCKPkSIizLAhBQ",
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
        s: '< {"agentId":"dcd43579ae65fdd9f7cda0c6c2727171","agentName":"<hostname>","capabilities":["compose","exec","metrics","events","dd:request-timeout","dd:container-sync","dd:container-event","dd:logs","event-replay"],"compose":{"version":"5.8.1","composeGo":"v2.17.0","sandbox":{"mode":"auto","active":true,"abi":8}},"dockerVersion":"29.1.3","hostname":"<hostname>","mode":"standard","uptime":"2.344630662s","v3":true,"version":"{{version}}"}',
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
        s: '{"time":"2026-12-28T21:15:06.112163089Z","level":"INFO","msg":"","event":"api_request","actor":"127.0.0.1","method":"GET","path":"/_portwing/info","outcome":"allowed","status":200,"duration_ms":0.486243,"role":"full","key_id":"dba8b2e2c03c2da5"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-28T21:15:06.112445084Z","level":"WARN","msg":"ed25519 authentication failed","ip":"127.0.0.1","reason":"replay"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-28T21:15:06.112464253Z","level":"INFO","msg":"","event":"auth_failure","actor":"127.0.0.1","method":"GET","path":"/_portwing/info","outcome":"denied"}',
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
        s: "> X-Portwing-Key-ID: dba8b2e2c03c2da5",
      },
      {
        k: "out",
        s: "> X-Portwing-Timestamp: 1798491906",
      },
      {
        k: "out",
        s: "> X-Portwing-Nonce: 5f10ae44f37af1c1a390daa7cc998293",
      },
      {
        k: "out",
        s: "> X-Portwing-Signature: fMuo3Atu3HeC7CyjfJVVXhR89PlhPBxxHaIXdGQwQlLHoQfCr5JSA11S2Gn3jrOAr4gpA18T2zDr2wfeuHz1Ag",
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
        s: '{"time":"2026-12-28T21:15:06.419220967Z","level":"WARN","msg":"ed25519 authentication failed","ip":"127.0.0.1","reason":"timestamp-skew"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-28T21:15:06.419231162Z","level":"INFO","msg":"","event":"auth_failure","actor":"127.0.0.1","method":"GET","path":"/_portwing/info","outcome":"denied"}',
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
        s: "> X-Portwing-Key-ID: 5fc72f07d0742f83",
      },
      {
        k: "out",
        s: "> X-Portwing-Timestamp: 1798492506",
      },
      {
        k: "out",
        s: "> X-Portwing-Nonce: 9d03309593c5c4c12bf36f879949d139",
      },
      {
        k: "out",
        s: "> X-Portwing-Signature: xSMAkwUiUTN7faScSQe7uiNwWIwHAJSv9EYyvYdrFwz_2cLLgXxiyOuL5q_Uvf2pZ-IxQPbdzXUvBKid1emeBw",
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
        s: '{"time":"2026-12-28T21:15:06.726001637Z","level":"WARN","msg":"ed25519 authentication failed","ip":"127.0.0.1","reason":"unknown-key"}',
      },
      {
        k: "out",
        s: '{"time":"2026-12-28T21:15:06.726015738Z","level":"INFO","msg":"","event":"auth_failure","actor":"127.0.0.1","method":"GET","path":"/_portwing/info","outcome":"denied"}',
      },
    ],
  },
];
