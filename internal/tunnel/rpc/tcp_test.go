//go:build linux || darwin

package rpc

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func startTCPTestTarget(t *testing.T, serve func(*net.TCPConn) error) (int, <-chan error) {
	t.Helper()
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatalf("listen target: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		defer ln.Close()
		conn, err := ln.AcceptTCP()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		done <- serve(conn)
	}()
	return ln.Addr().(*net.TCPAddr).Port, done
}

func TestTCPClientHalfCloseKeepsResponse(t *testing.T) {
	port, targetDone := startTCPTestTarget(t, func(conn *net.TCPConn) error {
		data, err := io.ReadAll(conn)
		if err != nil {
			return err
		}
		if string(data) != "request\x00binary" {
			t.Errorf("target read = %q", data)
		}
		if _, err := conn.Write([]byte("response\x00binary")); err != nil {
			return err
		}
		return conn.CloseWrite()
	})
	p := newRPCPair(t, nil, nil)
	sess, err := p.client.OpenTCP(context.Background(), TCPRequest{Host: "127.0.0.1", Port: port})
	if err != nil {
		t.Fatalf("OpenTCP: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	out := collect(sess)
	if _, err := sess.Write([]byte("request\x00binary")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := sess.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	data, rerr := out.WaitDone(t, 5*time.Second)
	if !errors.Is(rerr, io.EOF) || string(data) != "response\x00binary" {
		t.Fatalf("output = (%q, %v), want response and EOF", data, rerr)
	}
	if err := <-targetDone; err != nil {
		t.Fatalf("target: %v", err)
	}
	if err := p.waitServer(t); err != nil {
		t.Fatalf("Serve: %v", err)
	}
}

func TestTCPTargetHalfCloseKeepsInput(t *testing.T) {
	received := make(chan []byte, 1)
	port, targetDone := startTCPTestTarget(t, func(conn *net.TCPConn) error {
		if _, err := conn.Write([]byte("greeting\x00")); err != nil {
			return err
		}
		if err := conn.CloseWrite(); err != nil {
			return err
		}
		data, err := io.ReadAll(conn)
		received <- data
		return err
	})
	p := newRPCPair(t, nil, nil)
	sess, err := p.client.OpenTCP(context.Background(), TCPRequest{Host: "127.0.0.1", Port: port})
	if err != nil {
		t.Fatalf("OpenTCP: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	out := collect(sess)
	data, rerr := out.WaitDone(t, 5*time.Second)
	if !errors.Is(rerr, io.EOF) || string(data) != "greeting\x00" {
		t.Fatalf("output = (%q, %v), want greeting and EOF", data, rerr)
	}
	if _, err := sess.Write([]byte("late-input\x00")); err != nil {
		t.Fatalf("Write after target half-close: %v", err)
	}
	if err := sess.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	select {
	case got := <-received:
		if string(got) != "late-input\x00" {
			t.Fatalf("target late input = %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("target did not receive input after its output half-close")
	}
	if err := <-targetDone; err != nil {
		t.Fatalf("target: %v", err)
	}
	if err := p.waitServer(t); err != nil {
		t.Fatalf("Serve: %v", err)
	}
}

func TestTCPTargetConnectFailureIsRejectedBeforeUse(t *testing.T) {
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatalf("reserve target port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	p := newRPCPair(t, nil, nil)
	if _, err := p.client.OpenTCP(context.Background(), TCPRequest{Host: "127.0.0.1", Port: port}); err == nil {
		t.Fatal("OpenTCP to a closed target succeeded")
	}
	_ = p.waitServer(t)
}
