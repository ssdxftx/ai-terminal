package mcp

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestAbsoluteURLIgnoresRequestHost(t *testing.T) {
	s := &Server{}
	got := s.absoluteURL(context.Background(), mcp.CallToolRequest{}, "/transfer/download?x=1")
	if got != "/transfer/download?x=1" {
		t.Fatalf("url = %q", got)
	}
}

func TestAbsoluteURLUsesConfiguredPublicBase(t *testing.T) {
	s := &Server{publicBaseURL: "https://mcp.example.com"}
	got := s.absoluteURL(context.Background(), mcp.CallToolRequest{}, "/transfer/download?x=1")
	if got != "https://mcp.example.com/transfer/download?x=1" {
		t.Fatalf("url = %q", got)
	}
}

func TestFSAndExecLimits(t *testing.T) {
	s := &Server{}
	for i := 0; i < maxConcurrentFSPerUser; i++ {
		if !s.acquireFSTool(1) {
			t.Fatalf("fs acquire %d failed", i)
		}
	}
	if s.acquireFSTool(1) {
		t.Fatal("per-user fs limit was not enforced")
	}
	for i := 0; i < maxConcurrentFSTools-maxConcurrentFSPerUser; i++ {
		if !s.acquireFSTool(2) {
			t.Fatalf("global fs acquire %d failed", i)
		}
	}
	if s.acquireFSTool(3) {
		t.Fatal("global fs limit was not enforced")
	}
	s.releaseFSTool(1)
	if !s.acquireFSTool(3) {
		t.Fatal("released fs slot was not reusable")
	}

	for i := 0; i < maxConcurrentExecPerUser; i++ {
		if !s.acquireUserExec(1) {
			t.Fatalf("exec acquire %d failed", i)
		}
	}
	if s.acquireUserExec(1) {
		t.Fatal("per-user exec limit was not enforced")
	}
	if !s.acquireUserExec(2) {
		t.Fatal("other users were blocked")
	}
	s.releaseUserExec(1)
	if !s.acquireUserExec(1) {
		t.Fatal("released exec slot was not reusable")
	}
}
