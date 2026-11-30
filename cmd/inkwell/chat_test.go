package main

import (
	"strings"
	"testing"
)

func collect(ui *chatUI) []string {
	var got []string
	for {
		select {
		case s := <-ui.inputs:
			got = append(got, s)
		default:
			return got
		}
	}
}

func TestFeedKeepsPastedNewlinesTogether(t *testing.T) {
	ui := &chatUI{inputs: make(chan string, 16), quit: make(chan struct{})}
	rest, pasting := ui.feed([]byte("\x1b[200~line one\nline two\r\nline three\x1b[201~\r"), false)
	if len(rest) != 0 || pasting {
		t.Fatalf("rest %q pasting %v", rest, pasting)
	}
	got := collect(ui)
	if len(got) != 1 || got[0] != "line one\nline two\nline three" {
		t.Fatalf("got %q", got)
	}
}

func TestFeedSplitAcrossReads(t *testing.T) {
	ui := &chatUI{inputs: make(chan string, 16), quit: make(chan struct{})}
	input := "\x1b[200~多行\n请求\x1b[201~\r"
	var rest []byte
	pasting := false
	// Feed one byte at a time: markers and UTF-8 runes are split across reads.
	for i := 0; i < len(input); i++ {
		rest, pasting = ui.feed(append(rest, input[i]), pasting)
	}
	got := collect(ui)
	if len(got) != 1 || got[0] != "多行\n请求" {
		t.Fatalf("got %q", got)
	}
}

func TestFeedTypingAndBackspace(t *testing.T) {
	ui := &chatUI{inputs: make(chan string, 16), quit: make(chan struct{})}
	ui.feed([]byte("helx\x7flo\x1b[A\r"), false)
	if got := collect(ui); strings.Join(got, "|") != "hello" {
		t.Fatalf("got %q", got)
	}
}

func TestFeedQueuesWhileWorking(t *testing.T) {
	ui := &chatUI{inputs: make(chan string, 16), quit: make(chan struct{}), working: true}
	ui.feed([]byte("next task\r"), false)
	if len(collect(ui)) != 0 || len(ui.queued) != 1 || ui.queued[0] != "next task" {
		t.Fatalf("queued %q", ui.queued)
	}
}
