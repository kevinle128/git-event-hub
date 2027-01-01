package stream

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/coder/websocket"

	"git-event-hub/pkg/prevents"
)

// Project is the repositories of one source, as a machine learns them.
type Project struct {
	Provider prevents.Provider `json:"provider"`
	Repos    []string          `json:"repos"`
}

type projectsFrame struct {
	Type     string    `json:"type"`
	Projects []Project `json:"projects"`
}

// Conn is the socket of one machine after its hello. One goroutine writes, so
// "ready" is always the first frame, and no context of a delivery ever reaches
// the socket: the library closes a socket whose read or write context ends.
type Conn struct {
	ws       *websocket.Conn
	projects func() []Project
	events   chan []byte
	reload   chan struct{}
	closed   chan struct{}
	finished chan struct{} // the close handshake is over
	once     sync.Once

	mu      sync.Mutex
	waiting *batch // the delivery that waits for acks, guarded by mu
}

// batch holds the ids of one delivery.
type batch struct {
	left  map[string]bool // sent or about to be sent, without an ack
	acked []string
	done  chan struct{} // closed when left is empty
}

// NewConn wraps an accepted socket. projects gives the current project list.
func NewConn(ws *websocket.Conn, projects func() []Project) *Conn {
	return &Conn{
		ws: ws, projects: projects, events: make(chan []byte), reload: make(chan struct{}, 1),
		closed: make(chan struct{}), finished: make(chan struct{}),
	}
}

// Serve writes "ready", takes the acks and pings the machine until the socket
// ends. A machine that misses two pongs in a row is closed.
func (c *Conn) Serve(ping time.Duration) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); c.write() }()
	go func() { defer wg.Done(); c.ping(ping) }()
	for {
		_, data, err := c.ws.Read(context.Background())
		if err != nil {
			break
		}
		var f struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		}
		if json.Unmarshal(data, &f) == nil && f.Type == "ack" {
			c.ack(f.ID)
		}
	}
	c.Close(websocket.StatusNormalClosure, "")
	wg.Wait()
	<-c.finished
}

func (c *Conn) write() {
	data := c.projectList("ready")
	for {
		if err := c.ws.Write(context.Background(), websocket.MessageText, data); err != nil {
			c.Close(websocket.StatusInternalError, "write failed")
			return
		}
		select {
		case <-c.closed:
			return
		case data = <-c.events:
		case <-c.reload:
			data = c.projectList("projects")
		}
	}
}

func (c *Conn) projectList(frameType string) []byte {
	// Strings only, so the encoding cannot fail.
	data, _ := json.Marshal(projectsFrame{Type: frameType, Projects: c.projects()})
	return data
}

func (c *Conn) ping(interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	missed := 0
	for {
		select {
		case <-c.closed:
			return
		case <-t.C:
		}
		ctx, cancel := context.WithTimeout(context.Background(), interval)
		err := c.ws.Ping(ctx)
		cancel()
		if err == nil {
			missed = 0
			continue
		}
		if missed++; missed == 2 {
			c.Close(websocket.StatusGoingAway, "no pong")
			return
		}
	}
}

// Reload sends the project list again.
func (c *Conn) Reload() {
	select {
	case c.reload <- struct{}{}:
	default:
	}
}

// Close ends the socket with a close code. It does not wait: the handshake
// with a silent machine takes seconds.
func (c *Conn) Close(code websocket.StatusCode, reason string) {
	c.once.Do(func() {
		close(c.closed)
		go func() {
			defer close(c.finished)
			_ = c.ws.Close(code, reason)
		}()
	})
}

func (c *Conn) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

// expect makes the batch the one that takes the acks.
func (c *Conn) expect(events []prevents.Event) *batch {
	b := &batch{left: make(map[string]bool, len(events)), done: make(chan struct{})}
	for _, e := range events {
		b.left[e.ID] = true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waiting = b
	return b
}

func (c *Conn) ack(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b := c.waiting
	if b == nil || !b.left[id] {
		return
	}
	delete(b.left, id)
	b.acked = append(b.acked, id)
	if len(b.left) == 0 {
		close(b.done)
	}
}

// take ends the wait for b and returns the ids that got an ack.
func (c *Conn) take(b *batch) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waiting = nil
	return b.acked
}
