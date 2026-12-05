package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"google.golang.org/grpc"
	pb "github.com/Reinis-FRP/iron-proxy-ramusnet/internal/transformv1"
)

func credential(path string) (string, error) {
	v, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if len(v) == 0 {
		return "", fmt.Errorf("credential file %q is empty", path)
	}
	if strings.ContainsAny(string(v), "\r\n") {
		return "", fmt.Errorf("credential file %q contains a line ending", path)
	}
	return string(v), nil
}

func listen(path string) (net.Listener, error) {
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(path, 0660); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

func run() error {
	transform := flag.String("transform-socket", "", "private gRPC socket accessible to iron-proxy")
	client := flag.String("client-socket", "", "lease socket accessible to authorized helpers")
	user := flag.String("username-file", "", "file containing the RamusNet username")
	pass := flag.String("password-file", "", "file containing the RamusNet password")
	flag.Parse()
	if *transform == "" || *client == "" || *transform == *client {
		return errors.New("supply two distinct socket paths")
	}
	if *user == "" || *pass == "" {
		return errors.New("supply both -username-file and -password-file")
	}
	name, err := credential(*user)
	if err != nil {
		return err
	}
	password, err := credential(*pass)
	if err != nil {
		return err
	}
	// The service supervisor supplies separate protected parent directories for each socket.
	syscall.Umask(0077)
	rpc, err := listen(*transform)
	if err != nil {
		return err
	}
	defer rpc.Close()
	leases, err := listen(*client)
	if err != nil {
		return err
	}
	defer leases.Close()
	base, _ := url.Parse(ramusBase)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	b := newBroker(&upstream{base, transport, name, password}, 2*time.Minute)
	g := grpc.NewServer()
	pb.RegisterTransformServiceServer(g, b)
	defer g.Stop()
	errs := make(chan error, 2)
	go func() { errs <- g.Serve(rpc) }()
	go func() {
		for {
			c, err := leases.Accept()
			if err != nil {
				errs <- err
				return
			}
			go b.serveLease(c)
		}
	}()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	select {
	case <-ctx.Done():
		return nil
	case err := <-errs:
		return err
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
