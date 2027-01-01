// Command benchserver is a temporary TCP benchmark target for measuring a
// forwarded connection. It must only be run for the duration of a benchmark.
package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"jmsbench/internal/benchproto"
)

const (
	chunkSize = 32 * 1024
	binWidth  = 250 * time.Millisecond
)

type uploadStats struct {
	Bytes         int64   `json:"bytes"`
	Frames        int64   `json:"frames"`
	ServerSpanMs  float64 `json:"server_span_ms"`
	MaxGapMs      float64 `json:"max_gap_ms"`
	BinMs         int     `json:"bin_ms"`
	Bins          []int64 `json:"bins"`
	FirstFrameMs  float64 `json:"first_frame_ms,omitempty"`
	ThroughputMiB float64 `json:"server_mib_per_s"`
}

type uploadTracker struct {
	start        time.Time
	last         time.Time
	bytes        int64
	frames       int64
	maxGap       time.Duration
	bins         []int64
	binWidth     time.Duration
	firstFrameAt float64
}

func (u *uploadTracker) add(n int) {
	now := time.Now()
	if u.start.IsZero() {
		u.start = now
		u.last = now
		u.firstFrameAt = time.Since(processStart).Seconds() * 1000
	}
	if gap := now.Sub(u.last); gap > u.maxGap {
		u.maxGap = gap
	}
	u.last = now
	u.bytes += int64(n)
	u.frames++
	idx := int(now.Sub(u.start) / u.binWidth)
	for len(u.bins) <= idx {
		u.bins = append(u.bins, 0)
	}
	u.bins[idx] += int64(n)
}

func (u *uploadTracker) finish(end time.Time) uploadStats {
	if u.start.IsZero() {
		return uploadStats{BinMs: int(u.binWidth / time.Millisecond)}
	}
	if gap := end.Sub(u.last); gap > u.maxGap {
		u.maxGap = gap
	}
	span := end.Sub(u.start)
	idx := int(span / u.binWidth)
	for len(u.bins) <= idx {
		u.bins = append(u.bins, 0)
	}
	stats := uploadStats{
		Bytes:        u.bytes,
		Frames:       u.frames,
		ServerSpanMs: durationMs(span),
		MaxGapMs:     durationMs(u.maxGap),
		BinMs:        int(u.binWidth / time.Millisecond),
		Bins:         append([]int64(nil), u.bins...),
		FirstFrameMs: u.firstFrameAt,
	}
	if span > 0 {
		stats.ThroughputMiB = float64(u.bytes) / (1024 * 1024) / span.Seconds()
	}
	return stats
}

var processStart = time.Now()

func durationMs(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}

func main() {
	listen := flag.String("listen", "0.0.0.0:21001", "TCP address to listen on")
	flag.Parse()

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	log.Printf("benchserver listening on %s", ln.Addr())
	fmt.Printf("READY %s\n", ln.Addr())

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		_ = ln.Close()
	}()

	var wg sync.WaitGroup
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || strings.Contains(err.Error(), "use of closed network connection") {
				break
			}
			log.Printf("accept: %v", err)
			continue
		}
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
			_ = tc.SetKeepAlive(true)
			_ = tc.SetKeepAlivePeriod(30 * time.Second)
		}
		wg.Add(1)
		go func(c net.Conn) {
			defer wg.Done()
			defer c.Close()
			serveConn(c)
		}(conn)
	}
	wg.Wait()
}

func serveConn(conn net.Conn) {
	if _, err := conn.Write([]byte(benchproto.Greeting)); err != nil {
		return
	}
	br := bufio.NewReaderSize(conn, 256*1024)
	bw := bufio.NewWriterSize(conn, 64*1024)
	upload := uploadTracker{binWidth: binWidth}
	readBuf := make([]byte, 256*1024)
	for {
		typ, payload, err := benchproto.ReadFrameBuf(br, readBuf)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				log.Printf("read frame: %v", err)
			}
			return
		}
		switch typ {
		case benchproto.EchoRequest:
			if err := benchproto.WriteFrame(bw, benchproto.EchoResponse, payload); err != nil {
				return
			}
			if err := bw.Flush(); err != nil {
				return
			}
		case benchproto.UploadData:
			upload.add(len(payload))
		case benchproto.UploadEnd:
			stats := upload.finish(time.Now())
			body, _ := json.Marshal(stats)
			if err := benchproto.WriteFrame(bw, benchproto.UploadDone, body); err != nil {
				return
			}
			if err := bw.Flush(); err != nil {
				return
			}
			upload = uploadTracker{binWidth: binWidth}
		case benchproto.DownloadReq:
			if len(payload) != 8 {
				writeError(bw, "download request must be 8 bytes")
				return
			}
			count := int64(binary.BigEndian.Uint64(payload))
			if err := serveDownload(bw, count); err != nil {
				return
			}
		default:
			writeError(bw, fmt.Sprintf("unknown frame type %d", typ))
			return
		}
	}
}

func writeError(bw *bufio.Writer, msg string) {
	_ = benchproto.WriteFrame(bw, benchproto.ErrorResponse, []byte(msg))
	_ = bw.Flush()
}

func serveDownload(bw *bufio.Writer, count int64) error {
	buf := make([]byte, chunkSize)
	for i := range buf {
		buf[i] = byte(i)
	}
	for count > 0 {
		n := int64(len(buf))
		if count < n {
			n = count
		}
		if err := benchproto.WriteFrame(bw, benchproto.DownloadData, buf[:n]); err != nil {
			return err
		}
		count -= n
	}
	if err := benchproto.WriteFrame(bw, benchproto.DownloadDone, nil); err != nil {
		return err
	}
	return bw.Flush()
}
