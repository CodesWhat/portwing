// SPDX-License-Identifier: MIT

package drydock

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/protocol"
)

type countingLogSender struct {
	messages int
	bytes    int
}

func (s *countingLogSender) SendTypedMessage(_ string, data any) error {
	s.messages++
	if chunk, ok := data.(protocol.DDContainerLogChunkMessage); ok {
		s.bytes += len(chunk.Logs)
	}
	return nil
}

func BenchmarkForwardContainerLogStreamSmallFrames(b *testing.B) {
	line := strings.Repeat("x", 79) + "\n"
	var body bytes.Buffer
	for i := range 100_000 {
		hdr := make([]byte, 8)
		hdr[0] = 1
		if i%10 == 9 {
			hdr[0] = 2
		}
		hdr[7] = byte(len(line))
		body.Write(hdr)
		body.WriteString(line)
	}
	a := &Adapter{}
	msg := protocol.DDContainerLogRequestMessage{RequestID: "bench", ContainerID: "c"}

	b.ReportAllocs()
	var sender *countingLogSender
	for b.Loop() {
		sender = &countingLogSender{}
		if err := a.forwardContainerLogStream(context.Background(), sender, msg, bytes.NewReader(body.Bytes())); err != nil {
			b.Fatal(err)
		}
		if sender.bytes != 100_000*80 {
			b.Fatalf("bytes = %d", sender.bytes)
		}
	}
	b.ReportMetric(float64(sender.messages), "messages/op")
}
