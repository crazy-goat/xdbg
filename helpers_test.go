package main

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// dialCommandEngine plays Xdebug over TCP: it dials addr, sends <init>, then answers
// each command. `run` gets status="stopping", every other command a plain
// response. It sends output as stdout packets before the reply to `run`. It
// returns when the debugger closes the connection.
func dialCommandEngine(addr string, output ...string) error {
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte(dbgpPacket(xmlProlog + `<init fileuri="file:///d/index.php"/>`))); err != nil {
		return err
	}
	r := bufio.NewReader(c)
	for tx := 1; ; tx++ {
		cmd, err := r.ReadString(0)
		if err != nil {
			return nil // debugger closed the connection: done
		}
		name := strings.Fields(cmd)[0]
		status := "break"
		if name == "run" {
			status = "stopping"
			for _, o := range output {
				if _, err := c.Write([]byte(dbgpPacket(stdoutPacket(o)))); err != nil {
					return nil
				}
			}
		}
		reply := fmt.Sprintf(`<response command="%s" transaction_id="%d" status="%s" id="1"/>`, name, tx, status)
		if _, err := c.Write([]byte(dbgpPacket(xmlProlog + reply))); err != nil {
			return nil
		}
	}
}

// answer reads one command, replies with xml, and returns the complete command
// including the transaction id. The result channel is buffered so the engine
// goroutine can finish even if the test fails before receiving from it.
func (e *fakeEngine) answer(xml string) <-chan string {
	ch := make(chan string, 1)
	go func() {
		command, tx := e.readCmd()
		e.send(withTx(xml, tx))

		parts := strings.SplitN(command, " ", 2)
		command = parts[0] + " -i " + tx
		if len(parts) == 2 {
			command += " " + parts[1]
		}
		ch <- command
	}()
	return ch
}

// newActiveSession returns a session connected to a fake engine and in state.
func newActiveSession(t *testing.T, state string) (*session, *fakeEngine) {
	t.Helper()
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	s.cur = newEngineConn(s, conn)
	s.cur.state = state
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	s.cur.startReader()
	return s, eng
}

// Lock takes the write lock of seqMu and ignores a refusal, to park a call.
func (g *seqGate) Lock() {
	_ = g.acquire(true, false) // never refused
}

// pendingEntry is a pending breakpoint with what the current engine answered
// for it.
type pendingEntry struct {
	bp
	engineBP
}

func pendingEntries(s *session) []pendingEntry {
	var entries []pendingEntry
	for _, p := range s.pending {
		entries = append(entries, pendingEntry{p, s.cur.engineBP(p.qid)})
	}
	return entries
}

// applied records id as the engine id of b, and returns b.
func applied(s *session, id string, b bp) bp {
	s.cur.setEngineBP(b.qid, engineBP{id: id})
	return b
}

// rejected records msg as the error of the last apply of b, and returns b.
func rejected(s *session, msg string, b bp) bp {
	s.cur.setEngineBP(b.qid, engineBP{err: msg})
	return b
}

// engineIDAt is the engine id of the pending entry i.
func engineIDAt(s *session, i int) string { return s.cur.engineBP(s.pending[i].qid).id }
