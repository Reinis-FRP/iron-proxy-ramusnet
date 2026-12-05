package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	pb "github.com/Reinis-FRP/iron-proxy-ramusnet/internal/transformv1"
)

const virtualHost = "ramusnet-session.invalid"
const ticketHeader = "X-Ramus-Ticket"

type lease struct {
	ctx       context.Context
	mu        sync.Mutex
	attempted bool
	active    *session
}

type ticket struct {
	lease     *lease
	operation string
	read      readRequest
}

type broker struct {
	pb.UnimplementedTransformServiceServer
	up      *upstream
	ttl     time.Duration
	slots   chan struct{}
	mu      sync.Mutex
	tickets map[string]ticket
}

func newBroker(up *upstream, ttl time.Duration) *broker {
	return &broker{up: up, ttl: ttl, slots: make(chan struct{}, 32), tickets: make(map[string]ticket)}
}

// Each open socket owns one lease. Its next ticket supersedes any unused one.
func (b *broker) serveLease(c net.Conn) {
	defer c.Close()
	select {
	case b.slots <- struct{}{}:
		defer func() { <-b.slots }()
	default:
		return
	}
	end := time.Now().Add(b.ttl)
	ctx, cancel := context.WithDeadline(context.Background(), end)
	l := &lease{ctx: ctx}
	var prev string
	defer func() {
		cancel()
		b.mu.Lock()
		delete(b.tickets, prev)
		b.mu.Unlock()
	}()
	c.SetDeadline(end)
	scanner := bufio.NewScanner(c)
	scanner.Buffer(make([]byte, 256), 32<<10)
	for scanner.Scan() {
		op := scanner.Text()
		var read readRequest
		if payload, ok := strings.CutPrefix(op, "read "); ok {
			if json.Unmarshal([]byte(payload), &read) != nil || read.Op == "" {
				return
			}
			op = "read"
		} else if op != "open" && op != "workspaces" {
			return
		}
		var random [32]byte
		if _, err := rand.Read(random[:]); err != nil {
			return
		}
		b.mu.Lock()
		delete(b.tickets, prev)
		prev = hex.EncodeToString(random[:])
		b.tickets[prev] = ticket{l, op, read}
		b.mu.Unlock()
		if _, err := c.Write([]byte(prev + "\n")); err != nil {
			return
		}
	}
}

func answer(code int, body []byte) *pb.TransformRequestResponse {
	// v0.61's gRPC protocol uses REJECT for every locally served HTTP response.
	return &pb.TransformRequestResponse{
		Action: pb.TransformAction_TRANSFORM_ACTION_REJECT,
		Response: &pb.HttpResponse{
			StatusCode: int32(code),
			Headers: map[string]*pb.HeaderValues{
				"Content-Type":  {Values: []string{"application/json"}},
				"Cache-Control": {Values: []string{"no-store"}},
			},
			Body: body,
		},
	}
}

func (b *broker) TransformRequest(ctx context.Context, in *pb.TransformRequestRequest) (*pb.TransformRequestResponse, error) {
	r := in.GetRequest()
	denied := answer(http.StatusForbidden, []byte(`{"error":"operation refused"}`))
	if r == nil || r.Host != virtualHost || r.Method != "POST" || in.GetContext().GetSni() != virtualHost || in.GetContext().GetTunnel().GetTarget() != virtualHost+":443" {
		return denied, nil
	}
	path := strings.TrimPrefix(r.Url, "https://"+virtualHost)
	if path != "/open" && path != "/workspaces" && path != "/read" {
		return denied, nil
	}
	var tokens []string
	for k, v := range r.Headers {
		if strings.EqualFold(k, ticketHeader) {
			tokens = append(tokens, v.GetValues()...)
		}
	}
	if len(tokens) != 1 {
		return denied, nil
	}
	b.mu.Lock()
	t, ok := b.tickets[tokens[0]]
	delete(b.tickets, tokens[0])
	b.mu.Unlock()
	if !ok || "/"+t.operation != path {
		return denied, nil
	}
	l := t.lease
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ctx.Err() != nil {
		return denied, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(l.ctx, cancel)
	defer cancel()
	defer stop()
	var data []byte
	var err error
	switch t.operation {
	case "open":
		if l.attempted {
			return denied, nil
		}
		l.attempted = true
		s := b.up.newSession()
		err = s.login(ctx)
		if err == nil {
			l.active = s
		}
		data = []byte(`{"ready":true}`)
	case "read":
		if l.active == nil {
			return denied, nil
		}
		data, err = l.active.read(ctx, t.read)
	case "workspaces":
		if l.active == nil {
			return denied, nil
		}
		data, err = l.active.workspaces(ctx)
	}
	if err != nil {
		l.active = nil
		return answer(502, []byte(`{"error":"RamusNet request failed"}`)), nil
	}
	if l.ctx.Err() != nil {
		return denied, nil
	}
	return answer(200, data), nil
}

// Synthetic operations must never forward an upstream response to the helper.
func (b *broker) TransformResponse(context.Context, *pb.TransformResponseRequest) (*pb.TransformResponseResponse, error) {
	return &pb.TransformResponseResponse{Action: pb.TransformAction_TRANSFORM_ACTION_REJECT, ModifiedResponse: answer(403, []byte(`{"error":"unexpected upstream response"}`)).Response}, nil
}
