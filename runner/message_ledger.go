package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/agent"
)

// messageState is how far the delivery of a message got.
type messageState string

const (
	// messageSending: a turn with the message was about to be sent. When a later
	// run finds this, the agent may have received it.
	messageSending      messageState = "sending"
	messageDelivered    messageState = "delivered"
	messageNotDelivered messageState = "not_delivered"
)

type messageRecord struct {
	State  messageState `json:"state"`
	Reason string       `json:"reason,omitempty"`
	// Kind and TextSha256 say what was sent. The ledger fills them in.
	Kind       agent.UserTurnKind `json:"kind,omitempty"`
	TextSha256 string             `json:"textSha256,omitempty"`
}

// messageLedgerRetention is how long a session's file is kept after its last
// change. A server offers a message for a day at most.
const messageLedgerRetention = 7 * 24 * time.Hour

// messageLedger remembers what became of a session's messages, by delivery id,
// in a file that outlives the run. It never holds a message's text. When the
// file cannot be used the ledger works in memory only: a repeat after a restart
// is then not recognized, but no message is lost.
type messageLedger struct {
	path   string
	logger *slog.Logger

	mu      sync.Mutex
	records map[string]messageRecord
}

func openMessageLedger(dir, sessionID string, logger *slog.Logger) *messageLedger {
	l := &messageLedger{logger: logger, records: map[string]messageRecord{}}
	if dir == "" {
		logger.Warn("session messages: no state directory; deliveries are remembered for this run only", "sessionId", sessionID)
		return l
	}
	removeOldLedgers(dir)
	sum := sha256.Sum256([]byte(sessionID))
	l.path = filepath.Join(dir, hex.EncodeToString(sum[:])+".json")
	raw, err := os.ReadFile(l.path)
	if errors.Is(err, fs.ErrNotExist) {
		return l
	}
	if err == nil {
		err = json.Unmarshal(raw, &l.records)
	}
	if err != nil || l.records == nil {
		l.records = map[string]messageRecord{}
		logger.Warn("session messages: earlier deliveries cannot be read", "sessionId", sessionID, "err", err)
	}
	return l
}

func (l *messageLedger) get(id string) messageRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.records[id]
}

func (l *messageLedger) set(batch []*sessionMessage, record messageRecord) {
	l.mu.Lock()
	defer l.mu.Unlock()
	before := maps.Clone(l.records)
	for _, msg := range batch {
		record.Kind, record.TextSha256 = agent.UserTurnSessionMessage, textDigest(msg.Text)
		l.records[msg.DeliveryID] = record
	}
	if l.path == "" || maps.Equal(before, l.records) {
		return
	}
	if err := l.write(); err != nil {
		l.logger.Warn("session messages: cannot record a delivery; a restart may repeat it", "err", err)
	}
}

// write replaces the file as a whole and has it on disk before it returns.
func (l *messageLedger) write() (err error) {
	raw, err := json.Marshal(l.records)
	if err != nil {
		return fmt.Errorf("encode: %w", err)
	}
	dir := filepath.Dir(l.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create directory: %w", err)
	}
	f, err := os.CreateTemp(dir, ".ledger-*")
	if err != nil {
		return fmt.Errorf("create: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.Remove(f.Name())
		}
	}()
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write: %w", err)
	}
	if err := os.Rename(f.Name(), l.path); err != nil {
		return fmt.Errorf("replace: %w", err)
	}
	return nil
}

func removeOldLedgers(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) > messageLedgerRetention {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}
