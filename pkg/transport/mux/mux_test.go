package mux

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/rushteam/beauty/pkg/transport/framing"
)

func TestQueue(t *testing.T) {
	q := New(2, 3, 2)
	for _, id := range []uint32{1, 1, 2, 2, 0, 0, 0} {
		b := []byte{byte(id)}
		if err := q.TrySend(Frame{id, b}); err != nil {
			t.Fatal(err)
		}
		b[0] = 4
	}
	for _, id := range []uint32{0, 3} {
		if q.TrySend(Frame{Stream: id}) != ErrFull {
			t.Fatal(id)
		}
	}
	q.Close()
	for _, id := range []uint32{0, 0, 1, 0, 2, 1, 2} {
		f, err := q.Next(t.Context())
		if err != nil || f.Stream != id || f.Data[0] != byte(id) {
			t.Fatal(f, err)
		}
	}
	if _, err := q.Next(t.Context()); err != io.EOF {
		t.Fatal(err)
	}
	if q.TrySend(Frame{}) != io.ErrClosedPipe {
		t.Fatal("closed")
	}
}

func TestResetAndCancel(t *testing.T) {
	q := New(1, 1, 1)
	if err := q.TrySend(Frame{Stream: 1}); err != nil {
		t.Fatal(err)
	}
	if q.Reset(1) != 1 || q.Reset(1) != 0 {
		t.Fatal("reset")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := q.Next(ctx); err != context.Canceled {
		t.Fatal(err)
	}
}

func TestPipe(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	q := New(1, 10, 1)
	done := make(chan error, 1)
	go func() {
		for {
			f, err := q.Next(t.Context())
			if err == nil {
				err = Write(a, f)
			}
			if err != nil {
				done <- err
				return
			}
		}
	}()
	for i := byte(0); i < 10; i++ {
		if err := q.TrySend(Frame{1, []byte{i}}); err != nil {
			t.Fatal(err)
		}
	}
	q.Close()
	for i := byte(0); i < 10; i++ {
		f, err := Read(b)
		if err != nil || f.Stream != 1 || !bytes.Equal(f.Data, []byte{i}) {
			t.Fatal(f, err)
		}
	}
	if err := <-done; err != io.EOF {
		t.Fatal(err)
	}
	if _, err := Read(bytes.NewReader([]byte{0, 0, 0, 1, 0})); err != ErrInvalidFrame {
		t.Fatal(err)
	}
	if _, err := Read(bytes.NewReader([]byte{1, 0, 0, 0})); !errors.Is(err, framing.ErrFrameTooLarge) {
		t.Fatal(err)
	}
}

// 相同队列和拷贝成本。FIFO 将小消息追加到原流，分流将它放到控制流。
func BenchmarkBacklog(b *testing.B) {
	for _, tc := range []struct {
		name string
		id   uint32
	}{{"FIFO", 1}, {"Control", 0}} {
		b.Run(tc.name, func(b *testing.B) {
			q := New(1, 65, 4)
			bulk := Frame{1, make([]byte, 16<<10)}
			small := Frame{tc.id, []byte{1}}
			var ahead int64
			for b.Loop() {
				for range 64 {
					if err := q.TrySend(bulk); err != nil {
						b.Fatal(err)
					}
				}
				if err := q.TrySend(small); err != nil {
					b.Fatal(err)
				}
				seen := false
				for range 65 {
					f, err := q.Next(b.Context())
					if err != nil {
						b.Fatal(err)
					}
					if len(f.Data) == 1 {
						seen = true
					} else if !seen {
						ahead += int64(len(f.Data))
					}
				}
			}
			b.ReportMetric(float64(ahead)/float64(b.N), "bytes-before-control")
		})
	}
}

func TestFreshBurst(t *testing.T) {
	q := New(1, 2, 1)
	if err := q.TrySend(Frame{Stream: 0}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Next(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []uint32{1, 0, 0} {
		if err := q.TrySend(Frame{Stream: id}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []uint32{0, 1, 0} {
		if f, err := q.Next(t.Context()); err != nil || f.Stream != id {
			t.Fatalf("got stream %d, want %d, err=%v", f.Stream, id, err)
		}
	}
}

func TestFrameBoundaries(t *testing.T) {
	for _, size := range []int{0, MaxPayload, MaxPayload + 1} {
		var b bytes.Buffer
		f := Frame{Stream: ^uint32(0), Data: bytes.Repeat([]byte{0xab}, size)}
		err := Write(&b, f)
		if size > MaxPayload {
			if !errors.Is(err, framing.ErrFrameTooLarge) || b.Len() != 0 {
				t.Fatal(err, b.Len())
			}
			if !errors.Is(New(1, 1, 1).TrySend(f), framing.ErrFrameTooLarge) {
				t.Fatal("oversize queued")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		g, err := Read(&b)
		if err != nil || g.Stream != f.Stream || !bytes.Equal(f.Data, g.Data) {
			t.Fatal(size, err)
		}
	}
	for _, tc := range []struct {
		b    []byte
		want error
	}{
		{nil, io.EOF}, {[]byte{0, 0, 0}, io.ErrUnexpectedEOF}, {[]byte{0, 0, 0, 4, 0}, io.ErrUnexpectedEOF},
		{[]byte{0xff, 0xff, 0xff, 0xff}, framing.ErrFrameTooLarge},
	} {
		if _, err := Read(bytes.NewReader(tc.b)); !errors.Is(err, tc.want) {
			t.Fatal(err)
		}
	}
}

func TestConcurrentClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	q := New(8, 64, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	var sent [8]int
	for i := range sent {
		wg.Go(func() {
			<-start
			for j := range 64 {
				err := q.TrySend(Frame{Stream: uint32(i + 1), Data: []byte{byte(j)}})
				if errors.Is(err, io.ErrClosedPipe) {
					break
				}
				if err != nil {
					t.Error(err)
					return
				}
				sent[i]++
			}
		})
	}
	close(start)
	var received [8]int
	for {
		f, err := q.Next(ctx)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		i := f.Stream - 1
		if int(f.Data[0]) != received[i] {
			t.Fatalf("out of order stream %d", f.Stream)
		}
		received[i]++
		q.Close()
	}
	wg.Wait()
	if sent != received {
		t.Fatalf("sent %v, received %v", sent, received)
	}
}

func TestCloseWakesConsumer(t *testing.T) {
	q := New(1, 1, 1)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := q.Next(ctx); done <- err }()
	q.Close()
	if err := <-done; err != io.EOF {
		t.Fatal(err)
	}
}
