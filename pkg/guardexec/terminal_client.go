package guardexec

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/guardbinding"
)

// terminalClientWriteTimeout bounds one record write to the terminal
// executor, whose socket reader never waits on the container.
const terminalClientWriteTimeout = 10 * time.Second

// terminalClientStream is the daemon side of one terminal session: the
// request line, then records out and frames in (design 4.4).
type terminalClientStream struct {
	conn    net.Conn
	reader  *bufio.Reader
	writeMu sync.Mutex
}

// OpenTerminalStream connects to the terminal executor socket and sends the
// session's request line. It is the daemon's Stream client: nothing from the
// request becomes argv, environment or shell text on either side.
func OpenTerminalStream(ctx context.Context, socket string, intent json.RawMessage, binding guardbinding.Binding) (agentpkg.TerminalStream, error) {
	params, err := json.Marshal(TerminalSessionParams{Intent: intent, Binding: binding})
	if err != nil {
		return nil, err
	}
	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, err
	}
	stream := &terminalClientStream{conn: conn, reader: bufio.NewReaderSize(conn, MaxTerminalRecordBytes)}
	if err := stream.write(Request{Version: ProtocolVersion, Op: OpTerminalContainerSession, Params: params}); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return stream, nil
}

func (s *terminalClientStream) write(value any) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = s.conn.SetWriteDeadline(time.Now().Add(terminalClientWriteTimeout))
	return writeRecord(s.conn, value)
}

// ReadEvent reads the next executor frame. An oversized, undecodable or
// unknown frame is an error; EOF before a result means the instance ended.
func (s *terminalClientStream) ReadEvent() (agentpkg.TerminalEvent, error) {
	line, err := readLine(s.reader, MaxTerminalRecordBytes)
	if err != nil {
		return agentpkg.TerminalEvent{}, err
	}
	var frame Frame
	if err := json.Unmarshal(line, &frame); err != nil {
		return agentpkg.TerminalEvent{}, fmt.Errorf("undecodable executor frame: %w", err)
	}
	switch frame.Type {
	case FrameError:
		return agentpkg.TerminalEvent{Type: agentpkg.TerminalEventError, Code: frame.Code}, nil
	case FrameOpened:
		return agentpkg.TerminalEvent{Type: agentpkg.TerminalEventOpened}, nil
	case FrameOut:
		var data []byte
		if err := json.Unmarshal(frame.Payload, &data); err != nil || len(data) == 0 || len(data) > MaxTerminalOutputChunk {
			return agentpkg.TerminalEvent{}, errors.New("malformed executor output frame")
		}
		return agentpkg.TerminalEvent{Type: agentpkg.TerminalEventOut, Data: data}, nil
	case FrameResult:
		var result TerminalSessionResult
		if err := json.Unmarshal(frame.Payload, &result); err != nil {
			return agentpkg.TerminalEvent{}, errors.New("malformed executor result frame")
		}
		return agentpkg.TerminalEvent{Type: agentpkg.TerminalEventResult, Reason: result.Reason, Cleanup: result.Cleanup}, nil
	}
	return agentpkg.TerminalEvent{}, fmt.Errorf("unexpected executor frame %q", frame.Type)
}

func (s *terminalClientStream) SendInput(data []byte) error {
	return s.write(TerminalRecord{Type: TerminalRecordInput, Data: data})
}

func (s *terminalClientStream) SendResize(cols, rows int) error {
	return s.write(TerminalRecord{Type: TerminalRecordResize, Cols: cols, Rows: rows})
}

func (s *terminalClientStream) SendCredit(n int) error {
	return s.write(TerminalRecord{Type: TerminalRecordCredit, N: n})
}

func (s *terminalClientStream) SendClose() error {
	return s.write(TerminalRecord{Type: TerminalRecordClose})
}

func (s *terminalClientStream) Close() error { return s.conn.Close() }
