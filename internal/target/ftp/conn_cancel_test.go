package ftp

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

func TestCancelInFlightFTPCommand(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	host, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	noop := make(chan struct{})
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = conn.Write([]byte("220 ready\r\n"))
		scanner := bufio.NewScanner(conn)
		for scanner.Scan() {
			verb, _, _ := strings.Cut(scanner.Text(), " ")
			switch verb {
			case "USER":
				_, _ = conn.Write([]byte("230 logged in\r\n"))
			case "FEAT":
				_, _ = conn.Write([]byte("500 features unavailable\r\n"))
			case "NOOP":
				close(noop)
			default:
				_, _ = conn.Write([]byte("200 OK\r\n"))
			}
		}
	}()
	remote, err := dialFTP(spec{"host": host, "port": port})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- remote.Ping(ctx) }()
	select {
	case <-noop:
	case <-time.After(5 * time.Second):
		t.Fatal("FTP server did not receive NOOP")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Ping = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("FTP control command remained blocked after cancellation")
	}
	select {
	case <-serverDone:
	case <-time.After(time.Second):
		t.Fatal("FTP connection remained open after cancellation")
	}
}
