package wire

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"runtime"
	"strings"
	"testing"
	"time"
)

// idleServer answers one IDLE on serverConn: it sends the continuation, then
// runs during with the server reader, then expects DONE and ends the command
// with afterDone (which may finish a line begun in during).
func idleServer(t *testing.T, serverConn net.Conn, during func(tag string), afterDone func(tag string) string) <-chan string {
	t.Helper()
	result := make(chan string, 1)
	go func() {
		reader := bufio.NewReader(serverConn)
		idle, err := reader.ReadString('\n')
		if err != nil {
			result <- "idle read failed: " + err.Error()
			return
		}
		tag := strings.Fields(idle)[0]
		if _, err := io.WriteString(serverConn, "+ idling\r\n"); err != nil {
			result <- "continuation write failed: " + err.Error()
			return
		}
		during(tag)
		done, err := reader.ReadString('\n')
		if err != nil {
			result <- "DONE read failed: " + err.Error()
			return
		}
		_, _ = io.WriteString(serverConn, afterDone(tag))
		result <- done
	}()
	return result
}

// An IDLE lease is read on the caller's goroutine: no reader goroutine stays
// parked per connection for the length of the lease.
func TestIdleLeaseKeepsNoReaderGoroutine(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	client := &Client{conn: clientConn, r: bufio.NewReader(clientConn), caps: Capabilities{Idle: true}}
	waiting := make(chan struct{})
	done := idleServer(t, serverConn, func(string) { close(waiting) }, func(tag string) string { return tag + " OK idle done\r\n" })
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := client.IdleUntilChange(ctx)
		result <- err
	}()
	<-waiting
	time.Sleep(20 * time.Millisecond)
	buffer := make([]byte, 1<<20)
	stacks := string(buffer[:runtime.Stack(buffer, true)])
	if strings.Contains(stacks, "IdleUntilChange.func") {
		t.Fatalf("an IDLE lease keeps a goroutine besides its caller:\n%s", stacks)
	}
	cancel()
	if err := <-result; !errors.Is(err, ErrIdleEnded) {
		t.Fatalf("IdleUntilChange() = %v, want ErrIdleEnded", err)
	}
	if line := <-done; line != "DONE\r\n" {
		t.Fatalf("server saw %q, want DONE", line)
	}
}

// A lease that ends while the server is in the middle of a response line keeps
// what was read: the rest of the line follows DONE and the change is reported.
func TestIdleLeaseEndingMidLineKeepsTheLine(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	client := &Client{conn: clientConn, r: bufio.NewReader(clientConn), caps: Capabilities{Idle: true}}
	half := make(chan struct{})
	done := idleServer(t, serverConn, func(string) {
		_, _ = io.WriteString(serverConn, "* 7 EXI")
		close(half)
	}, func(tag string) string { return "STS\r\n" + tag + " OK idle done\r\n" })
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	var changed bool
	go func() {
		var err error
		changed, err = client.IdleUntilChange(ctx)
		result <- err
	}()
	<-half
	time.Sleep(20 * time.Millisecond)
	cancel()
	if err := <-result; err != nil || !changed {
		t.Fatalf("IdleUntilChange() = %t, %v; want the change the server began before DONE", changed, err)
	}
	if line := <-done; line != "DONE\r\n" {
		t.Fatalf("server saw %q, want DONE", line)
	}
	// The connection is left at the next command's answer.
	go func() {
		reader := bufio.NewReader(serverConn)
		line, _ := reader.ReadString('\n')
		_, _ = io.WriteString(serverConn, strings.Fields(line)[0]+" OK noop\r\n")
	}()
	if _, err := client.Command(context.Background(), "NOOP"); err != nil {
		t.Fatalf("Command() after the lease = %v", err)
	}
}

// A change during the lease ends it at once, without waiting for the lease.
func TestIdleChangeEndsTheLease(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	client := &Client{conn: clientConn, r: bufio.NewReader(clientConn), caps: Capabilities{Idle: true}}
	done := idleServer(t, serverConn, func(string) {
		_, _ = io.WriteString(serverConn, "* 8 EXISTS\r\n")
	}, func(tag string) string { return tag + " OK idle done\r\n" })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	started := time.Now()
	changed, err := client.IdleUntilChange(ctx)
	if err != nil || !changed {
		t.Fatalf("IdleUntilChange() = %t, %v; want a change", changed, err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("a change took %s to end the lease", elapsed)
	}
	if line := <-done; line != "DONE\r\n" {
		t.Fatalf("server saw %q, want DONE", line)
	}
}

// Over TLS, interrupting the lease's read with a deadline leaves the TLS
// stream usable: DONE goes out, its answer is read, and the next command works.
func TestIdleLeaseEndOverTLSLeavesTheConnectionUsable(t *testing.T) {
	certificate, roots := wireLocalCertificate(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	served := make(chan string, 1)
	go func() {
		raw, err := listener.Accept()
		if err != nil {
			served <- err.Error()
			return
		}
		connection := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
		defer connection.Close()
		reader := bufio.NewReader(connection)
		idle, err := reader.ReadString('\n')
		if err != nil {
			served <- err.Error()
			return
		}
		tag := strings.Fields(idle)[0]
		_, _ = io.WriteString(connection, "+ idling\r\n")
		_, _ = io.WriteString(connection, "* 9 EX")
		done, _ := reader.ReadString('\n')
		_, _ = io.WriteString(connection, "ISTS\r\n"+tag+" OK idle done\r\n")
		noop, _ := reader.ReadString('\n')
		_, _ = io.WriteString(connection, strings.Fields(noop)[0]+" OK noop\r\n")
		served <- done
	}()
	raw, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	secured := tls.Client(raw, &tls.Config{ServerName: "localhost", RootCAs: roots, MinVersion: tls.VersionTLS12})
	defer secured.Close()
	client := &Client{conn: secured, r: bufio.NewReaderSize(secured, readBufferBytes), caps: Capabilities{Idle: true}}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	changed, err := client.IdleUntilChange(ctx)
	if err != nil || !changed {
		t.Fatalf("IdleUntilChange() = %t, %v; want the change the server began", changed, err)
	}
	if _, err := client.Command(context.Background(), "NOOP"); err != nil {
		t.Fatalf("Command() after the lease = %v", err)
	}
	if line := <-served; line != "DONE\r\n" {
		t.Fatalf("server saw %q, want DONE", line)
	}
}
