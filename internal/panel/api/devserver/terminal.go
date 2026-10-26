//go:build devserver

package main

import (
	"bytes"
	"context"
	"fmt"
	"sync"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
)

// devTerminals stands in for the agents: terminals on the node the fixtures name (echoNode)
// get a tiny echo "shell", so the real SPA, its WebAssembly emulator and the panel's CSP can be
// exercised end to end; every other node is offline, as in a panel without agents.
type devTerminals struct {
	mu       sync.Mutex
	echoNode string
}

func (d *devTerminals) setEchoNode(id string) {
	d.mu.Lock()
	d.echoNode = id
	d.mu.Unlock()
}

func (d *devTerminals) OpenTerminal(_ context.Context, nodeID string, req core.TerminalRequest) (core.TerminalSession, error) {
	d.mu.Lock()
	echo := d.echoNode != "" && nodeID == d.echoNode
	d.mu.Unlock()
	if !echo {
		return nil, agentsrv.ErrNodeOffline
	}
	s := &echoSession{events: make(chan core.TerminalEvent, 64), cols: req.Cols, rows: req.Rows}
	s.events <- core.TerminalEvent{Started: true, Shell: "/bin/sh"}
	s.events <- core.TerminalEvent{Data: []byte("devserver echo shell (no real container)\r\n$ ")}
	return s, nil
}

type echoSession struct {
	mu         sync.Mutex
	events     chan core.TerminalEvent
	line       []byte
	cols, rows int
	ended      bool
	end        core.TerminalEnd
}

func (s *echoSession) Events() <-chan core.TerminalEvent { return s.events }

func (s *echoSession) End() core.TerminalEnd {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.end
}

func (s *echoSession) emit(b []byte) {
	select {
	case s.events <- core.TerminalEvent{Data: b}:
	default:
	}
}

func (s *echoSession) Input(data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return fmt.Errorf("ended")
	}
	for _, c := range data {
		switch c {
		case '\r', '\n':
			cmd := string(bytes.TrimSpace(s.line))
			s.line = nil
			switch {
			case cmd == "exit":
				s.emit([]byte("\r\n"))
				s.finishLocked(core.TerminalEnd{ExitCode: 0})
				return nil
			case cmd == "stty size":
				s.emit([]byte(fmt.Sprintf("\r\n%d %d\r\n$ ", s.rows, s.cols)))
			case len(cmd) > 5 && cmd[:5] == "echo ":
				s.emit([]byte("\r\n" + cmd[5:] + "\r\n$ "))
			case cmd == "":
				s.emit([]byte("\r\n$ "))
			default:
				s.emit([]byte("\r\nsh: " + cmd + ": not found\r\n$ "))
			}
		case 0x7f:
			if len(s.line) > 0 {
				s.line = s.line[:len(s.line)-1]
				s.emit([]byte("\b \b"))
			}
		default:
			s.line = append(s.line, c)
			s.emit([]byte{c})
		}
	}
	return nil
}

func (s *echoSession) Resize(cols, rows int) error {
	s.mu.Lock()
	s.cols, s.rows = cols, rows
	s.mu.Unlock()
	return nil
}

func (s *echoSession) finishLocked(e core.TerminalEnd) {
	if !s.ended {
		s.ended, s.end = true, e
		close(s.events)
	}
}

func (s *echoSession) Close() {
	s.mu.Lock()
	s.finishLocked(core.TerminalEnd{ExitCode: 129})
	s.mu.Unlock()
}
