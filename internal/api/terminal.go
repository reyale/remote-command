package api

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// A terminal of an agent travels as frames in both directions, over an HTTP
// connection that was upgraded for it. A frame is its kind, the length of what
// follows in two bytes, and that. A receiver skips kinds that it does not know.
const (
	TerminalUpgrade = "agentctl-terminal"

	FrameData = 'd' // what was typed, or what the terminal shows
	FrameSize = 's' // to the agent: columns and rows, two bytes each; comes first
	FramePing = 'p' // every few seconds, both ways, so that a dead connection is noticed
	FrameEnd  = 'e' // from the agent, last: one byte, 0 if the terminal closed normally

	pingEvery = 5 * time.Second
	pingLimit = 20 * time.Second
	maxFrame  = 32 << 10
)

var errSilent = errors.New("nothing was heard for a while")

// Frames sends and receives frames. One goroutine may receive; any may send.
type Frames struct {
	c    io.ReadWriteCloser
	r    *bufio.Reader
	mu   sync.Mutex
	once sync.Once
	done chan struct{}
}

// NewFrames starts pinging. r reads from c, and may hold something already.
func NewFrames(c io.ReadWriteCloser, r *bufio.Reader) *Frames {
	f := &Frames{c: c, r: r, done: make(chan struct{})}
	go func() {
		for {
			select {
			case <-f.done:
				return
			case <-time.After(pingEvery):
				if f.Send(FramePing, nil) != nil {
					return
				}
			}
		}
	}()
	return f
}

func (f *Frames) Close() { f.once.Do(func() { close(f.done); f.c.Close() }) }

func (f *Frames) Send(kind byte, b []byte) error {
	if len(b) > maxFrame {
		return errors.New("the frame is too long")
	}
	x := append(binary.BigEndian.AppendUint16([]byte{kind}, uint16(len(b))), b...)
	f.mu.Lock()
	defer f.mu.Unlock()
	_, err := f.c.Write(x)
	return err
}

// Receive returns the next frame that is not a ping. If the other side falls
// silent, it closes the connection.
func (f *Frames) Receive() (byte, []byte, error) {
	for {
		// Only while reading: a slow screen here says nothing about the other side.
		var silent bool
		var mu sync.Mutex
		t := time.AfterFunc(pingLimit, func() { mu.Lock(); silent = true; mu.Unlock(); f.Close() })
		kind, b, err := f.next()
		t.Stop()
		mu.Lock()
		if silent {
			err = errSilent
		}
		mu.Unlock()
		if err != nil || kind != FramePing {
			return kind, b, err
		}
	}
}

func (f *Frames) next() (byte, []byte, error) {
	var head [3]byte
	if _, err := io.ReadFull(f.r, head[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint16(head[1:])
	if n > maxFrame {
		return 0, nil, errors.New("the frame is too long")
	}
	b := make([]byte, n)
	_, err := io.ReadFull(f.r, b)
	return head[0], b, err
}

// Size makes the contents of a size frame, and ParseSize reads them.
func Size(cols, rows uint16) []byte {
	return binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(nil, cols), rows)
}

func ParseSize(b []byte) (cols, rows uint16, ok bool) {
	if len(b) != 4 {
		return 0, 0, false
	}
	cols, rows = binary.BigEndian.Uint16(b), binary.BigEndian.Uint16(b[2:])
	return cols, rows, cols > 0 && rows > 0 && cols <= 2000 && rows <= 2000
}

// Terminal opens the terminal of an agent, also one on another node.
func (c *Client) Terminal(name string) (*Frames, error) {
	req, err := http.NewRequest("POST", "http://agentctl"+AgentPath(name, "terminal"), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", TerminalUpgrade)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if rw, ok := resp.Body.(io.ReadWriteCloser); ok && resp.StatusCode == http.StatusSwitchingProtocols {
		return NewFrames(rw, bufio.NewReader(rw)), nil
	}
	defer resp.Body.Close()
	var e Error
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&e) == nil && e.Message != "" {
		return nil, errors.New(e.Message)
	}
	return nil, fmt.Errorf("the daemon replied %s", resp.Status)
}
