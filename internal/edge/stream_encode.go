// SPDX-License-Identifier: MIT

package edge

import (
	"encoding/base64"
	"encoding/json"
)

// appendStreamMessage appends the JSON encoding of a protocol.StreamMessage
// whose Data is the standard base64 of chunk. The bytes match what
// json.Marshal produces for that struct: field order, omitempty on the two
// ids, and encoding/json's string escaping. dst may be nil; the result is
// sized once so base64 is written straight into it.
func appendStreamMessage(dst []byte, requestID, sessionID string, chunk []byte) []byte {
	encLen := base64.StdEncoding.EncodedLen(len(chunk))
	need := len(`{"requestId":,"sessionId":,"data":""}`) + len(requestID) + len(sessionID) + encLen + 8
	if dst == nil {
		dst = make([]byte, 0, need)
	}
	dst = append(dst, '{')
	if requestID != "" {
		dst = append(dst, `"requestId":`...)
		dst = appendJSONString(dst, requestID)
		dst = append(dst, ',')
	}
	if sessionID != "" {
		dst = append(dst, `"sessionId":`...)
		dst = appendJSONString(dst, sessionID)
		dst = append(dst, ',')
	}
	dst = append(dst, `"data":"`...)
	n := len(dst)
	dst = append(dst, make([]byte, encLen)...)
	base64.StdEncoding.Encode(dst[n:], chunk)
	return append(dst, '"', '}')
}

// appendJSONString appends s as a JSON string. Plain printable ASCII is copied
// directly; anything that encoding/json would escape (quotes, backslashes,
// control bytes, HTML characters, invalid UTF-8, U+2028/9) goes through
// json.Marshal so the output cannot drift from the standard encoder.
func appendJSONString(dst []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x7f || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			b, err := json.Marshal(s)
			if err != nil {
				// Marshaling a string cannot fail; fall back to empty.
				return append(dst, `""`...)
			}
			return append(dst, b...)
		}
	}
	dst = append(dst, '"')
	dst = append(dst, s...)
	return append(dst, '"')
}
