package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/coder/websocket"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"

	"git-event-hub/internal/hub"
	"git-event-hub/internal/sink/stream"
)

// closeWrongKey is the close code of a hello without the admin key.
const closeWrongKey websocket.StatusCode = 4401

var machineIDRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

type helloFrame struct {
	Type      string `json:"type"`
	V         int    `json:"v"`
	Key       string `json:"key"`
	MachineID string `json:"machineId"`
	Name      string `json:"name"`
}

// stream serves GET /api/stream, the event stream of one machine. The key is
// in the first frame, not in the URL, so it does not get into access logs.
func (s *Server) stream(c echo.Context) error {
	ws, err := websocket.Accept(c.Response(), c.Request(), nil)
	if err != nil {
		return nil // Accept has answered
	}
	hello, ok := s.readHello(ws)
	if !ok {
		return nil
	}
	conn := stream.NewConn(ws, s.hub.Projects)
	// The request context says nothing about a hijacked connection.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	disconnect, err := s.hub.Connect(ctx, hello.MachineID, hello.Name, conn)
	switch {
	case errors.Is(err, hub.ErrStopping):
		_ = ws.Close(websocket.StatusGoingAway, "the hub is stopping")
		return nil
	case err != nil:
		s.log.Error("connecting a machine failed", zap.String("machine", hello.MachineID), zap.Error(err))
		_ = ws.Close(websocket.StatusInternalError, "storage error")
		return nil
	}
	defer disconnect()
	_, ping := s.hub.StreamTiming()
	conn.Serve(ping)
	return nil
}

// readHello reads the first frame and checks it. It closes the socket and
// returns false when the frame does not open a stream.
func (s *Server) readHello(ws *websocket.Conn) (helloFrame, bool) {
	var hello helloFrame
	timeout, _ := s.hub.StreamTiming()
	// A read context that ends closes the socket without a close code, so a
	// timer closes it instead.
	late := time.AfterFunc(timeout, func() { _ = ws.Close(websocket.StatusPolicyViolation, "no hello in time") })
	_, data, err := ws.Read(context.Background())
	if !late.Stop() {
		return hello, false
	}
	if err != nil {
		_ = ws.CloseNow()
		return hello, false
	}
	if json.Unmarshal(data, &hello) != nil || hello.Type != "hello" {
		_ = ws.Close(websocket.StatusProtocolError, "the first frame is not a hello")
		return hello, false
	}
	// An unset key refuses every machine, as the subscription API does.
	want := s.getenv(s.cfg.Current().API.AdminTokenEnv)
	if want == "" || !equal(hello.Key, want) {
		_ = ws.Close(closeWrongKey, "wrong key")
		return hello, false
	}
	if hello.V != 1 || !machineIDRE.MatchString(hello.MachineID) {
		_ = ws.Close(websocket.StatusProtocolError, "v must be 1 and machineId a UUID")
		return hello, false
	}
	return hello, true
}
