// Command benchclient measures latency, connection setup, throughput, and
// latency under load through an already-established TCP endpoint (typically a
// local SSH or jms forward). It emits one JSON document per invocation.
package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"jmsbench/internal/benchproto"
)

const (
	binWidth = 250 * time.Millisecond
	readBuf  = 1 << 20
)

type errorRecord struct {
	Index   int    `json:"index,omitempty"`
	Phase   string `json:"phase,omitempty"`
	Message string `json:"message"`
}

type uploadStats struct {
	Bytes         int64   `json:"bytes"`
	Frames        int64   `json:"frames"`
	ServerSpanMs  float64 `json:"server_span_ms"`
	MaxGapMs      float64 `json:"max_gap_ms"`
	BinMs         int     `json:"bin_ms"`
	Bins          []int64 `json:"bins"`
	FirstFrameMs  float64 `json:"first_frame_ms,omitempty"`
	ServerMiBPerS float64 `json:"server_mib_per_s"`
}

func durationMs(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}

func main() {
	if len(os.Args) < 2 {
		fatal("usage: benchclient <latency|connect|throughput|load> [flags]")
	}
	switch os.Args[1] {
	case "latency":
		runLatency(os.Args[2:])
	case "connect":
		runConnect(os.Args[2:])
	case "throughput":
		runThroughput(os.Args[2:])
	case "load":
		runLoad(os.Args[2:])
	default:
		fatal("unknown mode %q", os.Args[1])
	}
}

func dialReady(addr string, timeout time.Duration) (*net.TCPConn, *bufio.Reader, *bufio.Writer, error) {
	raw, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("dial %s: %w", addr, err)
	}
	conn, ok := raw.(*net.TCPConn)
	if !ok {
		_ = raw.Close()
		return nil, nil, nil, fmt.Errorf("dial %s: not a TCP connection", addr)
	}
	_ = conn.SetNoDelay(true)
	_ = conn.SetKeepAlive(true)
	_ = conn.SetKeepAlivePeriod(30 * time.Second)
	if err := conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		_ = conn.Close()
		return nil, nil, nil, err
	}
	var greeting [len(benchproto.Greeting)]byte
	if _, err := io.ReadFull(conn, greeting[:]); err != nil {
		_ = conn.Close()
		return nil, nil, nil, fmt.Errorf("read greeting: %w", err)
	}
	if string(greeting[:]) != benchproto.Greeting {
		_ = conn.Close()
		return nil, nil, nil, fmt.Errorf("unexpected greeting %q", greeting[:])
	}
	_ = conn.SetReadDeadline(time.Time{})
	return conn, bufio.NewReaderSize(conn, 256*1024), bufio.NewWriterSize(conn, 256*1024), nil
}

func makeEchoRequest(size int, seed byte) []byte {
	buf := make([]byte, 5+size)
	buf[0] = benchproto.EchoRequest
	binary.BigEndian.PutUint32(buf[1:5], uint32(size))
	for i := 5; i < len(buf); i++ {
		buf[i] = byte(int(seed) + i*31)
	}
	return buf
}

func echoOnce(conn *net.TCPConn, br *bufio.Reader, req []byte, size int, buf []byte, timeout time.Duration) (float64, error) {
	start := time.Now()
	if err := conn.SetDeadline(start.Add(timeout)); err != nil {
		return 0, err
	}
	if err := writeAll(conn, req); err != nil {
		return 0, err
	}
	typ, payload, err := benchproto.ReadFrameBuf(br, buf)
	elapsed := durationMs(time.Since(start))
	if err != nil {
		return 0, err
	}
	if typ != benchproto.EchoResponse {
		return 0, fmt.Errorf("unexpected echo response type %d", typ)
	}
	if len(payload) != size {
		return 0, fmt.Errorf("echo payload length %d, want %d", len(payload), size)
	}
	if !bytes.Equal(payload, req[5:]) {
		return 0, errors.New("echo payload mismatch")
	}
	return elapsed, nil
}

func writeAll(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

func runLatency(args []string) {
	fs := flag.NewFlagSet("latency", flag.ExitOnError)
	addr := fs.String("addr", "", "local TCP endpoint")
	label := fs.String("label", "", "label copied into output")
	size := fs.Int("size", 64, "echo payload bytes")
	count := fs.Int("count", 100, "sequential echo count per run")
	burst := fs.Int("burst", 0, "burst mode: frames per burst")
	rounds := fs.Int("rounds", 1, "burst mode rounds")
	gap := fs.Duration("gap", 10*time.Millisecond, "idle gap after each sequential echo")
	warmup := fs.Int("warmup", 10, "warmup echoes")
	timeout := fs.Duration("timeout", 5*time.Second, "per-echo timeout")
	_ = fs.Parse(args)
	if *addr == "" {
		fatal("latency: -addr is required")
	}
	conn, br, _, err := dialReady(*addr, *timeout)
	if err != nil {
		fatal("latency: %v", err)
	}
	defer conn.Close()
	req := makeEchoRequest(*size, 17)
	buf := make([]byte, readBuf)
	errs := make([]errorRecord, 0)
	for i := 0; i < *warmup; i++ {
		if _, err := echoOnce(conn, br, req, *size, buf, *timeout); err != nil {
			errs = append(errs, errorRecord{Index: i, Phase: "warmup", Message: err.Error()})
			break
		}
	}
	out := map[string]any{
		"kind":       "latency",
		"label":      *label,
		"addr":       *addr,
		"size":       *size,
		"warmup":     *warmup,
		"gap_ms":     durationMs(*gap),
		"samples_ms": []float64{},
		"errors":     errs,
	}
	if *burst > 0 {
		type burstRound struct {
			TotalMs    float64   `json:"total_ms"`
			ResponseMs []float64 `json:"response_ms"`
			InterGapMs []float64 `json:"inter_gap_ms"`
		}
		batch := bytes.Repeat(req, *burst)
		bursts := make([]burstRound, 0, *rounds)
		for r := 0; r < *rounds; r++ {
			start := time.Now()
			if err := conn.SetDeadline(start.Add(*timeout)); err != nil {
				errs = append(errs, errorRecord{Index: r, Phase: "burst", Message: err.Error()})
				break
			}
			if err := writeAll(conn, batch); err != nil {
				errs = append(errs, errorRecord{Index: r, Phase: "burst-write", Message: err.Error()})
				break
			}
			round := burstRound{
				ResponseMs: make([]float64, 0, *burst),
				InterGapMs: make([]float64, 0, *burst),
			}
			prev := start
			failed := false
			for i := 0; i < *burst; i++ {
				typ, payload, err := benchproto.ReadFrameBuf(br, buf)
				now := time.Now()
				if err != nil {
					errs = append(errs, errorRecord{Index: r*(*burst) + i, Phase: "burst-read", Message: err.Error()})
					failed = true
					break
				}
				if typ != benchproto.EchoResponse || !bytes.Equal(payload, req[5:]) {
					errs = append(errs, errorRecord{Index: r*(*burst) + i, Phase: "burst", Message: "bad echo response"})
					failed = true
					break
				}
				round.ResponseMs = append(round.ResponseMs, durationMs(now.Sub(start)))
				round.InterGapMs = append(round.InterGapMs, durationMs(now.Sub(prev)))
				prev = now
			}
			round.TotalMs = durationMs(time.Since(start))
			bursts = append(bursts, round)
			if failed {
				break
			}
		}
		out["mode"] = "burst"
		out["burst"] = *burst
		out["rounds"] = *rounds
		out["bursts"] = bursts
		out["errors"] = errs
	} else {
		samples := make([]float64, 0, *count)
		for i := 0; i < *count; i++ {
			ms, err := echoOnce(conn, br, req, *size, buf, *timeout)
			if err != nil {
				errs = append(errs, errorRecord{Index: i, Phase: "echo", Message: err.Error()})
				break
			}
			samples = append(samples, ms)
			if *gap > 0 {
				time.Sleep(*gap)
			}
		}
		out["mode"] = "seq"
		out["samples_ms"] = samples
		out["errors"] = errs
	}
	emit(out)
}

func connectProbe(addr string, timeout time.Duration) (float64, error) {
	start := time.Now()
	raw, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return 0, err
	}
	defer raw.Close()
	conn, ok := raw.(*net.TCPConn)
	if !ok {
		return 0, errors.New("not a TCP connection")
	}
	_ = conn.SetNoDelay(true)
	if err := conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return 0, err
	}
	var greeting [len(benchproto.Greeting)]byte
	if _, err := io.ReadFull(conn, greeting[:]); err != nil {
		return 0, err
	}
	elapsed := durationMs(time.Since(start))
	if string(greeting[:]) != benchproto.Greeting {
		return 0, fmt.Errorf("unexpected greeting %q", greeting[:])
	}
	return elapsed, nil
}

func runConnect(args []string) {
	fs := flag.NewFlagSet("connect", flag.ExitOnError)
	addr := fs.String("addr", "", "local TCP endpoint")
	label := fs.String("label", "", "label copied into output")
	count := fs.Int("count", 1, "measured connections")
	concurrency := fs.Int("concurrency", 1, "concurrent connection attempts")
	warmup := fs.Int("warmup", 0, "sequential warmup connections")
	timeout := fs.Duration("timeout", 15*time.Second, "per-connection timeout")
	_ = fs.Parse(args)
	if *addr == "" {
		fatal("connect: -addr is required")
	}
	if *count < 1 || *concurrency < 1 {
		fatal("connect: -count and -concurrency must be positive")
	}
	for i := 0; i < *warmup; i++ {
		_, _ = connectProbe(*addr, *timeout)
	}
	if *warmup > 0 {
		time.Sleep(100 * time.Millisecond)
	}
	samples := make([]float64, *count)
	ok := make([]bool, *count)
	errCh := make(chan errorRecord, *count)
	jobs := make(chan int)
	start := make(chan struct{})
	var wg sync.WaitGroup
	workers := *concurrency
	if workers > *count {
		workers = *count
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for idx := range jobs {
				ms, err := connectProbe(*addr, *timeout)
				if err != nil {
					errCh <- errorRecord{Index: idx, Phase: "connect", Message: err.Error()}
					continue
				}
				samples[idx] = ms
				ok[idx] = true
			}
		}()
	}
	go func() {
		for i := 0; i < *count; i++ {
			jobs <- i
		}
		close(jobs)
	}()
	wallStart := time.Now()
	close(start)
	wg.Wait()
	wall := durationMs(time.Since(wallStart))
	close(errCh)
	errs := make([]errorRecord, 0)
	for e := range errCh {
		errs = append(errs, e)
	}
	outSamples := make([]float64, 0, *count)
	for i, s := range samples {
		if ok[i] {
			outSamples = append(outSamples, s)
		}
	}
	emit(map[string]any{
		"kind":        "connect",
		"label":       *label,
		"addr":        *addr,
		"count":       *count,
		"concurrency": *concurrency,
		"warmup":      *warmup,
		"wall_ms":     wall,
		"samples_ms":  outSamples,
		"errors":      errs,
	})
}

func runThroughput(args []string) {
	fs := flag.NewFlagSet("throughput", flag.ExitOnError)
	addr := fs.String("addr", "", "local TCP endpoint")
	label := fs.String("label", "", "label copied into output")
	direction := fs.String("direction", "upload", "upload or download")
	total := fs.Int64("bytes", 64<<20, "payload bytes to transfer")
	chunk := fs.Int("chunk", 32*1024, "frame payload bytes")
	timeout := fs.Duration("timeout", 120*time.Second, "overall transfer timeout")
	_ = fs.Parse(args)
	if *addr == "" {
		fatal("throughput: -addr is required")
	}
	if *chunk < 1 || *chunk > benchproto.MaxFrameLength {
		fatal("throughput: invalid -chunk")
	}
	if *total < 1 {
		fatal("throughput: -bytes must be positive")
	}
	conn, br, bw, err := dialReady(*addr, 10*time.Second)
	if err != nil {
		fatal("throughput: %v", err)
	}
	defer conn.Close()
	start := time.Now()
	_ = conn.SetDeadline(start.Add(*timeout))
	buf := make([]byte, readBuf)
	errs := make([]errorRecord, 0)
	switch *direction {
	case "upload":
		payload := make([]byte, *chunk)
		var sent int64
		for sent < *total {
			n := int64(*chunk)
			if remaining := *total - sent; remaining < n {
				n = remaining
			}
			if err := benchproto.WriteFrame(bw, benchproto.UploadData, payload[:n]); err != nil {
				errs = append(errs, errorRecord{Phase: "upload-write", Message: err.Error()})
				break
			}
			sent += n
		}
		if len(errs) == 0 {
			if err := benchproto.WriteFrame(bw, benchproto.UploadEnd, nil); err != nil {
				errs = append(errs, errorRecord{Phase: "upload-end", Message: err.Error()})
			} else if err := bw.Flush(); err != nil {
				errs = append(errs, errorRecord{Phase: "upload-flush", Message: err.Error()})
			}
		}
		var stats uploadStats
		if len(errs) == 0 {
			got := false
			for !got {
				typ, payload, err := benchproto.ReadFrameBuf(br, buf)
				if err != nil {
					errs = append(errs, errorRecord{Phase: "upload-done", Message: err.Error()})
					break
				}
				switch typ {
				case benchproto.UploadDone:
					if err := json.Unmarshal(payload, &stats); err != nil {
						errs = append(errs, errorRecord{Phase: "upload-stats", Message: err.Error()})
					}
					got = true
				case benchproto.ErrorResponse:
					errs = append(errs, errorRecord{Phase: "upload", Message: string(payload)})
					got = true
				}
			}
		}
		elapsed := durationMs(time.Since(start))
		bytesOut := stats.Bytes
		if bytesOut == 0 {
			bytesOut = sent
		}
		mibPerS := 0.0
		if elapsed > 0 {
			mibPerS = float64(bytesOut) / (1024 * 1024) / (elapsed / 1000)
		}
		emit(map[string]any{
			"kind":             "throughput",
			"label":            *label,
			"addr":             *addr,
			"direction":        "upload",
			"requested_bytes":  *total,
			"bytes":            bytesOut,
			"elapsed_ms":       elapsed,
			"mib_per_s":        mibPerS,
			"server_mib_per_s": stats.ServerMiBPerS,
			"server":           stats,
			"bins":             stats.Bins,
			"bin_ms":           stats.BinMs,
			"errors":           errs,
		})
	case "download":
		req := make([]byte, 8)
		binary.BigEndian.PutUint64(req, uint64(*total))
		if err := benchproto.WriteFrame(bw, benchproto.DownloadReq, req); err != nil {
			fatal("throughput: write request: %v", err)
		}
		if err := bw.Flush(); err != nil {
			fatal("throughput: flush request: %v", err)
		}
		var received int64
		var bins []int64
		var maxGap time.Duration
		last := start
		firstMs := -1.0
		done := false
		for !done {
			typ, payload, err := benchproto.ReadFrameBuf(br, buf)
			now := time.Now()
			if gap := now.Sub(last); gap > maxGap {
				maxGap = gap
			}
			last = now
			if err != nil {
				errs = append(errs, errorRecord{Phase: "download-read", Message: err.Error()})
				break
			}
			switch typ {
			case benchproto.DownloadData:
				n := int64(len(payload))
				received += n
				if firstMs < 0 {
					firstMs = durationMs(now.Sub(start))
				}
				idx := int(now.Sub(start) / binWidth)
				for len(bins) <= idx {
					bins = append(bins, 0)
				}
				bins[idx] += n
			case benchproto.DownloadDone:
				done = true
			case benchproto.ErrorResponse:
				errs = append(errs, errorRecord{Phase: "download", Message: string(payload)})
				done = true
			default:
				errs = append(errs, errorRecord{Phase: "download", Message: fmt.Sprintf("unexpected frame type %d", typ)})
				done = true
			}
		}
		elapsed := durationMs(time.Since(start))
		if len(errs) == 0 && received != *total {
			errs = append(errs, errorRecord{Phase: "download", Message: fmt.Sprintf("received %d bytes, want %d", received, *total)})
		}
		mibPerS := 0.0
		if elapsed > 0 {
			mibPerS = float64(received) / (1024 * 1024) / (elapsed / 1000)
		}
		emit(map[string]any{
			"kind":            "throughput",
			"label":           *label,
			"addr":            *addr,
			"direction":       "download",
			"requested_bytes": *total,
			"bytes":           received,
			"elapsed_ms":      elapsed,
			"mib_per_s":       mibPerS,
			"first_byte_ms":   firstMs,
			"max_gap_ms":      durationMs(maxGap),
			"bins":            bins,
			"bin_ms":          int(binWidth / time.Millisecond),
			"errors":          errs,
		})
	default:
		fatal("throughput: -direction must be upload or download")
	}
}

type loadResult struct {
	Bytes       int64
	ElapsedMs   float64
	FirstByteMs float64
	MaxGapMs    float64
	Bins        []int64
	Server      *uploadStats
	Errors      []errorRecord
}

func runLoad(args []string) {
	fs := flag.NewFlagSet("load", flag.ExitOnError)
	probeAddr := fs.String("probe-addr", "", "local TCP endpoint for latency probes")
	loadAddr := fs.String("load-addr", "", "local TCP endpoint for load stream")
	label := fs.String("label", "", "label copied into output")
	direction := fs.String("direction", "upload", "upload or download load")
	duration := fs.Duration("duration", 12*time.Second, "total load duration")
	chunk := fs.Int("chunk", 32*1024, "load frame payload bytes")
	probeSize := fs.Int("probe-size", 64, "probe payload bytes")
	probeGap := fs.Duration("probe-gap", 10*time.Millisecond, "idle gap between probes")
	probeTimeout := fs.Duration("probe-timeout", 5*time.Second, "per-probe timeout")
	ramp := fs.Duration("ramp", 1*time.Second, "delay after load starts before probes")
	tail := fs.Duration("tail", 500*time.Millisecond, "stop probes before load ends")
	maxBytes := fs.Int64("max-bytes", 8<<30, "upper bound on load bytes")
	timeout := fs.Duration("timeout", 30*time.Second, "upload completion timeout after load")
	warmup := fs.Int("warmup", 10, "probe warmup echoes")
	_ = fs.Parse(args)
	if *probeAddr == "" || *loadAddr == "" {
		fatal("load: -probe-addr and -load-addr are required")
	}
	if *duration < 2**ramp {
		fatal("load: duration must exceed ramp")
	}
	if *chunk < 1 || *chunk > benchproto.MaxFrameLength {
		fatal("load: invalid -chunk")
	}
	if *direction != "upload" && *direction != "download" {
		fatal("load: -direction must be upload or download")
	}
	probeConn, probeBR, _, err := dialReady(*probeAddr, *probeTimeout)
	if err != nil {
		fatal("load: probe connect: %v", err)
	}
	defer probeConn.Close()
	probeReq := makeEchoRequest(*probeSize, 23)
	probeBuf := make([]byte, readBuf)
	for i := 0; i < *warmup; i++ {
		if _, err := echoOnce(probeConn, probeBR, probeReq, *probeSize, probeBuf, *probeTimeout); err != nil {
			fatal("load: probe warmup: %v", err)
		}
	}
	loadConn, loadBR, loadBW, err := dialReady(*loadAddr, *probeTimeout)
	if err != nil {
		fatal("load: load connect: %v", err)
	}
	defer loadConn.Close()

	loadStart := time.Now()
	deadline := loadStart.Add(*duration)
	started := make(chan struct{})
	var startOnce sync.Once
	markStarted := func() { startOnce.Do(func() { close(started) }) }
	resultCh := make(chan loadResult, 1)
	go func() {
		switch *direction {
		case "upload":
			resultCh <- runUploadLoad(loadConn, loadBR, loadBW, loadStart, deadline, *chunk, *maxBytes, *timeout, markStarted)
		case "download":
			resultCh <- runDownloadLoad(loadConn, loadBR, loadBW, loadStart, deadline, *maxBytes, marker{markStarted})
		}
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
	}
	if *ramp > 0 {
		time.Sleep(*ramp)
	}
	probeEnd := deadline.Add(-*tail)
	probeSamples := make([]float64, 0)
	probeOffsets := make([]float64, 0)
	probeErrs := make([]errorRecord, 0)
	var probeStartOffset float64
	if time.Now().Before(probeEnd) {
		probeStartOffset = durationMs(time.Since(loadStart))
		for time.Now().Before(probeEnd) {
			ms, err := echoOnce(probeConn, probeBR, probeReq, *probeSize, probeBuf, *probeTimeout)
			now := time.Now()
			if err != nil {
				probeErrs = append(probeErrs, errorRecord{Index: len(probeSamples), Phase: "probe", Message: err.Error()})
				break
			}
			probeSamples = append(probeSamples, ms)
			probeOffsets = append(probeOffsets, durationMs(now.Sub(loadStart))-ms)
			if *probeGap > 0 {
				remaining := time.Until(probeEnd)
				sleep := *probeGap
				if remaining < sleep {
					sleep = remaining
				}
				if sleep > 0 {
					time.Sleep(sleep)
				}
			}
		}
	}
	res := <-resultCh
	probe := map[string]any{
		"size":            *probeSize,
		"gap_ms":          durationMs(*probeGap),
		"start_offset_ms": probeStartOffset,
		"samples_ms":      probeSamples,
		"offsets_ms":      probeOffsets,
		"errors":          probeErrs,
	}
	loadOut := map[string]any{
		"bytes":         res.Bytes,
		"elapsed_ms":    res.ElapsedMs,
		"first_byte_ms": res.FirstByteMs,
		"max_gap_ms":    res.MaxGapMs,
		"bins":          res.Bins,
		"bin_ms":        int(binWidth / time.Millisecond),
		"errors":        res.Errors,
	}
	if res.Server != nil {
		loadOut["server"] = res.Server
		if res.Server.ServerSpanMs > 0 {
			loadOut["mib_per_s"] = res.Server.ServerMiBPerS
		}
	}
	if _, ok := loadOut["mib_per_s"]; !ok {
		if res.ElapsedMs > 0 {
			loadOut["mib_per_s"] = float64(res.Bytes) / (1024 * 1024) / (res.ElapsedMs / 1000)
		} else {
			loadOut["mib_per_s"] = 0.0
		}
	}
	emit(map[string]any{
		"kind":        "load",
		"label":       *label,
		"probe_addr":  *probeAddr,
		"load_addr":   *loadAddr,
		"direction":   *direction,
		"duration_ms": durationMs(*duration),
		"ramp_ms":     durationMs(*ramp),
		"tail_ms":     durationMs(*tail),
		"probe":       probe,
		"load":        loadOut,
	})
}

type marker struct{ f func() }

func (m marker) mark() { m.f() }

func runUploadLoad(conn *net.TCPConn, br *bufio.Reader, bw *bufio.Writer, start, deadline time.Time, chunk int, maxBytes int64, timeout time.Duration, markStarted func()) loadResult {
	res := loadResult{}
	payload := make([]byte, chunk)
	_ = conn.SetWriteDeadline(deadline.Add(timeout))
	var sent int64
	for sent < maxBytes && time.Now().Before(deadline) {
		n := int64(chunk)
		if remaining := maxBytes - sent; remaining < n {
			n = remaining
		}
		if err := benchproto.WriteFrame(bw, benchproto.UploadData, payload[:n]); err != nil {
			res.Errors = append(res.Errors, errorRecord{Phase: "upload-write", Message: err.Error()})
			markStarted()
			res.ElapsedMs = durationMs(time.Since(start))
			return res
		}
		sent += n
		if sent == int64(chunk) {
			if err := bw.Flush(); err != nil {
				res.Errors = append(res.Errors, errorRecord{Phase: "upload-flush", Message: err.Error()})
				markStarted()
				res.ElapsedMs = durationMs(time.Since(start))
				return res
			}
			markStarted()
		}
	}
	if err := bw.Flush(); err != nil {
		res.Errors = append(res.Errors, errorRecord{Phase: "upload-flush", Message: err.Error()})
		markStarted()
		res.ElapsedMs = durationMs(time.Since(start))
		return res
	}
	if err := benchproto.WriteFrame(bw, benchproto.UploadEnd, nil); err != nil {
		res.Errors = append(res.Errors, errorRecord{Phase: "upload-end", Message: err.Error()})
		markStarted()
		res.ElapsedMs = durationMs(time.Since(start))
		return res
	}
	if err := bw.Flush(); err != nil {
		res.Errors = append(res.Errors, errorRecord{Phase: "upload-flush-end", Message: err.Error()})
		markStarted()
		res.ElapsedMs = durationMs(time.Since(start))
		return res
	}
	markStarted()
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	buf := make([]byte, readBuf)
	for {
		typ, payload, err := benchproto.ReadFrameBuf(br, buf)
		if err != nil {
			res.Errors = append(res.Errors, errorRecord{Phase: "upload-done", Message: err.Error()})
			break
		}
		if typ == benchproto.UploadDone {
			var stats uploadStats
			if err := json.Unmarshal(payload, &stats); err != nil {
				res.Errors = append(res.Errors, errorRecord{Phase: "upload-stats", Message: err.Error()})
			} else {
				res.Server = &stats
				res.Bytes = stats.Bytes
				res.Bins = stats.Bins
				res.MaxGapMs = stats.MaxGapMs
				res.FirstByteMs = stats.FirstFrameMs
			}
			break
		}
		if typ == benchproto.ErrorResponse {
			res.Errors = append(res.Errors, errorRecord{Phase: "upload", Message: string(payload)})
			break
		}
	}
	res.ElapsedMs = durationMs(time.Since(start))
	if res.Bytes == 0 {
		res.Bytes = sent
	}
	return res
}

func runDownloadLoad(conn *net.TCPConn, br *bufio.Reader, bw *bufio.Writer, start, deadline time.Time, maxBytes int64, m marker) loadResult {
	res := loadResult{}
	req := make([]byte, 8)
	binary.BigEndian.PutUint64(req, uint64(maxBytes))
	if err := benchproto.WriteFrame(bw, benchproto.DownloadReq, req); err != nil {
		res.Errors = append(res.Errors, errorRecord{Phase: "download-request", Message: err.Error()})
		m.mark()
		res.ElapsedMs = durationMs(time.Since(start))
		return res
	}
	if err := bw.Flush(); err != nil {
		res.Errors = append(res.Errors, errorRecord{Phase: "download-request-flush", Message: err.Error()})
		m.mark()
		res.ElapsedMs = durationMs(time.Since(start))
		return res
	}
	if err := conn.SetReadDeadline(deadline); err != nil {
		res.Errors = append(res.Errors, errorRecord{Phase: "download-deadline", Message: err.Error()})
		m.mark()
		res.ElapsedMs = durationMs(time.Since(start))
		return res
	}
	buf := make([]byte, readBuf)
	last := start
	firstMs := -1.0
	var maxGap time.Duration
	for {
		typ, payload, err := benchproto.ReadFrameBuf(br, buf)
		now := time.Now()
		if gap := now.Sub(last); gap > maxGap {
			maxGap = gap
		}
		last = now
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() && !now.Before(deadline.Add(-50*time.Millisecond)) {
				// Normal end of the timed load window.
			} else if now.Before(deadline) {
				res.Errors = append(res.Errors, errorRecord{Phase: "download-read", Message: err.Error()})
			} else if !errors.Is(err, net.ErrClosed) {
				// A deadline at the end of the window is expected.
			}
			break
		}
		switch typ {
		case benchproto.DownloadData:
			n := int64(len(payload))
			if firstMs < 0 {
				firstMs = durationMs(now.Sub(start))
				m.mark()
			}
			res.Bytes += n
			idx := int(now.Sub(start) / binWidth)
			for len(res.Bins) <= idx {
				res.Bins = append(res.Bins, 0)
			}
			res.Bins[idx] += n
		case benchproto.DownloadDone:
			res.ElapsedMs = durationMs(time.Since(start))
			res.FirstByteMs = firstMs
			res.MaxGapMs = durationMs(maxGap)
			return res
		case benchproto.ErrorResponse:
			res.Errors = append(res.Errors, errorRecord{Phase: "download", Message: string(payload)})
			m.mark()
			res.ElapsedMs = durationMs(time.Since(start))
			res.FirstByteMs = firstMs
			res.MaxGapMs = durationMs(maxGap)
			return res
		default:
			res.Errors = append(res.Errors, errorRecord{Phase: "download", Message: fmt.Sprintf("unexpected frame type %d", typ)})
			m.mark()
			res.ElapsedMs = durationMs(time.Since(start))
			res.FirstByteMs = firstMs
			res.MaxGapMs = durationMs(maxGap)
			return res
		}
	}
	m.mark()
	res.ElapsedMs = durationMs(time.Since(start))
	res.FirstByteMs = firstMs
	res.MaxGapMs = durationMs(maxGap)
	return res
}

func emit(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		fatal("encode output: %v", err)
	}
}
