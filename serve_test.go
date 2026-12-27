package main

import (
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urfave/cli"
)

// The pod is ready as soon as the gRPC port is open, so without a database the
// service has to stop before that: a rolling update would replace healthy pods
// with ones that cannot answer.
func TestServeStopsWithoutDatabase(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	_ = ln.Close() // nobody listens there now

	app := cli.NewApp()
	configure(app)
	done := make(chan error, 1)
	go func() {
		done <- app.Run([]string{"claims-provider", "serve",
			"--postgres-host", "127.0.0.1", "--postgres-port", port,
			"--grpc-host", "127.0.0.1", "--grpc-port", "0"})
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "database") {
			t.Fatalf("err = %v, want one about the database", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serves without a database")
	}
}
