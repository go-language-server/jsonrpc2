// Copyright 2026 The Go Language Server Authors. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package jsonrpc2

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// A context derived from a request may still read it after its handler
// returns, so putIncomingRequest must leave it intact once Done exists.
func TestMaterializedRequestIsNotRecycled(t *testing.T) {
	ir := getIncomingRequest()
	ir.parent = t.Context()
	done := ir.Done()
	ir.cancel()

	putIncomingRequest(ir)

	if ir.parent == nil || ir.realCtx == nil {
		t.Fatalf("request was reset: parent=%v realCtx=%v", ir.parent, ir.realCtx)
	}
	if err := ir.Err(); !errors.Is(err, context.Canceled) {
		t.Errorf("Err() = %v, want %v", err, context.Canceled)
	}
	select {
	case <-done:
	default:
		t.Error("Done() is not closed")
	}
}

type observedContext struct {
	ctx  context.Context
	done <-chan struct{}
}

func TestRequestContextDoesNotLeakAcrossRequests(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	observed := make(chan observedContext, 2)
	unblock := make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	client, _ := newDirectPair(t, func(ctx context.Context, req *Request) (any, error) {
		observed <- observedContext{ctx: ctx, done: ctx.Done()}
		if req.Method() == "block" {
			<-unblock
		}
		return nil, nil
	})
	// Registered after the pair so a failure releases the handler before the
	// connections wait for it to return.
	t.Cleanup(release)

	if _, err := client.Call(ctx, "first", nil, nil); err != nil {
		t.Fatalf("Call first: %v", err)
	}
	first := <-observed

	blocked := make(chan error, 1)
	go func() {
		_, err := client.Call(ctx, "block", nil, nil)
		blocked <- err
	}()
	second := <-observed

	if err := first.ctx.Err(); !errors.Is(err, context.Canceled) {
		t.Errorf("first request's Err() = %v while the second is in flight, want %v", err, context.Canceled)
	}
	select {
	case <-first.done:
	default:
		t.Error("first request's Done() is not closed")
	}
	if first.ctx.Done() == second.done {
		t.Error("first request's context returns the second request's Done channel")
	}

	release()
	if err := <-blocked; err != nil {
		t.Fatalf("Call block: %v", err)
	}
}

type preempterFunc func(ctx context.Context, req *Request) (any, error)

func (f preempterFunc) Preempt(ctx context.Context, req *Request) (any, error) {
	return f(ctx, req)
}

func directCaller(h Handler, opts ...Option) func(*testing.T) func(*testing.T) {
	return func(t *testing.T) func(*testing.T) {
		client, _ := newDirectPair(t, h, opts...)
		return func(t *testing.T) {
			if _, err := client.Call(t.Context(), "void", nil, nil); err != nil {
				t.Fatalf("Call: %v", err)
			}
		}
	}
}

func batchCaller(h Handler) func(*testing.T) func(*testing.T) {
	return func(t *testing.T) func(*testing.T) {
		peer, server := newBatchServer(t, NewNDJSONStream, h)
		t.Cleanup(func() {
			_ = server.Close()
			<-server.Done()
			_ = peer.stream.Close()
		})
		return func(t *testing.T) {
			peer.writeFrame(t, `[{"jsonrpc":"2.0","method":"void","id":1}]`)
			if _, ok := peer.readFrame(t, 2*time.Second); !ok {
				t.Fatal("no batch response")
			}
		}
	}
}

func voidHandler(context.Context, *Request) (any, error) { return nil, nil }

func deriveCancel(ctx context.Context, _ *Request) (any, error) {
	_, cancel := context.WithCancel(ctx)
	defer cancel()
	return raw("1"), nil
}

// The goroutine context.propagateCancel starts for a context derived from the
// request context reads the request after the handler returns.
func TestDerivedContextSurvivesHandlerReturn(t *testing.T) {
	t.Parallel()

	cancelHandler, _ := CancelHandler(voidHandler)
	type valueKey struct{}

	for _, tc := range []struct {
		name  string
		start func(*testing.T) func(*testing.T)
	}{
		{name: "cancel handler", start: directCaller(cancelHandler)},
		{
			name: "timeout over value",
			start: directCaller(func(ctx context.Context, _ *Request) (any, error) {
				_, cancel := context.WithTimeout(context.WithValue(ctx, valueKey{}, 1), time.Hour)
				defer cancel()
				return nil, nil
			}),
		},
		{
			name: "after func",
			start: directCaller(func(ctx context.Context, _ *Request) (any, error) {
				context.AfterFunc(ctx, func() {})
				return nil, nil
			}),
		},
		{name: "batch member", start: batchCaller(deriveCancel)},
		{name: "preempter", start: directCaller(voidHandler, WithPreempter(preempterFunc(deriveCancel)))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call := tc.start(t)
			for range 2000 {
				call(t)
			}
		})
	}
}
