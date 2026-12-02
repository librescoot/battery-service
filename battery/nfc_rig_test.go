package battery

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"battery-service/battery/fsm"
	"github.com/librescoot/pn7150"
	"github.com/redis/go-redis/v9"
)

// rigOp is one HAL access seen by rigController: a command write or the start
// of a status read (address 0x0300).
type rigOp struct {
	at    time.Time
	cmd   fsm.BMSCommand
	write bool
}

// rigController is a PN7150 stand-in serving a constant ACTIVE frame. It runs
// the real reader NFC paths inside a synctest bubble.
type rigController struct {
	hal.HAL
	mu   sync.Mutex
	ops  []rigOp
	uid  []byte
	last uint16
	// zero serves all-zero status blocks, as read from an empty tag.
	zero bool
	// frame replaces the constant ACTIVE frame when set.
	frame    *rigFrame
	frames   int
	artifact bool
	// discoveryDelay models a slow RF discovery cycle. It applies to
	// StartDiscovery only: a sleeper holding nfcMu while another goroutine
	// waits for it would stall synctest, and the tag_absent poller only polls.
	discoveryDelay time.Duration
}

func (c *rigController) Initialize() error       { return nil }
func (c *rigController) Deinitialize()           {}
func (c *rigController) FullReinitialize() error { return nil }
func (c *rigController) StartDiscovery(uint) error {
	time.Sleep(c.discoveryDelay)
	return nil
}
func (c *rigController) StopDiscovery() error { return nil }
func (c *rigController) SelectTag(uint) error { return nil }

func (c *rigController) PollDiscovery() (hal.DiscoveryResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return hal.DiscoveryResult{Kind: hal.DiscoveryTags, Tags: []hal.Tag{{ID: c.uid}}}, nil
}

func (c *rigController) setUID(uid []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.uid = uid
}

func (c *rigController) setZero(zero bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.zero = zero
}

// rigFrame is a pack frame whose current moves on every read, as a pack writing
// its tag does, unless still is set. The next cold01 frames put sensors 0 and 1
// on -40 °C.
type rigFrame struct {
	state     BMSState
	faultCode uint16
	voltage   uint16
	cold01    int
	still     bool
}

func (c *rigController) setFrame(f rigFrame) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.frame = &f
}

func (c *rigController) ReadBinary(address uint16) ([]byte, error) {
	c.mu.Lock()
	// Verified reads repeat each block; record one op per status frame.
	newFrame := address == 0x0300 && c.last != 0x0300
	if newFrame {
		c.ops = append(c.ops, rigOp{at: time.Now()})
	}
	c.last = address
	zero := c.zero
	var frame rigFrame
	custom := c.frame != nil
	if custom {
		if newFrame {
			c.frames++
			c.artifact = c.frame.cold01 > 0
			if c.artifact {
				c.frame.cold01--
			}
		}
		frame = *c.frame
		frame.cold01 = 0
		if c.artifact {
			frame.cold01 = 1
		}
	}
	frames := c.frames
	c.mu.Unlock()
	data := make([]byte, 16)
	if zero {
		return data, nil
	}
	if custom {
		return rigFrameBlock(address, frame, frames), nil
	}
	switch address {
	case 0x0300:
		binary.LittleEndian.PutUint16(data, 50000)
		data[4], data[5] = 2, 28
		binary.LittleEndian.PutUint16(data[6:], 16000)
		binary.LittleEndian.PutUint16(data[8:], 33000)
		data[12], data[13] = 20, 20
	case 0x0310:
		binary.LittleEndian.PutUint32(data, uint32(BMSStateActive))
		copy(data[4:], "T-UNU2220509")
	case 0x0320:
		copy(data, "0007")
		data[14], data[15] = 20, 20
	}
	return data, nil
}

func rigFrameBlock(address uint16, f rigFrame, n int) []byte {
	data := make([]byte, 16)
	switch address {
	case 0x0300:
		binary.LittleEndian.PutUint16(data, f.voltage)
		if !f.still {
			binary.LittleEndian.PutUint16(data[2:], uint16(int16(-1-n%7)))
		}
		data[4], data[5] = 2, 28
		binary.LittleEndian.PutUint16(data[6:], 16000)
		binary.LittleEndian.PutUint16(data[8:], 33000)
		binary.LittleEndian.PutUint16(data[10:], f.faultCode)
		data[12], data[13] = 20, 20
		if f.cold01 > 0 {
			data[12], data[13] = byte(0x100+sensors01ExtremeCold), byte(0x100+sensors01ExtremeCold)
		}
		data[14] = 100
	case 0x0310:
		binary.LittleEndian.PutUint32(data, uint32(f.state))
		copy(data[4:], "T-UNU2220509")
	case 0x0320:
		copy(data, "0007")
		data[14], data[15] = 20, 20
	}
	return data
}

func (c *rigController) WriteBinary(_ uint16, data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ops = append(c.ops, rigOp{at: time.Now(), cmd: fsm.BMSCommand(binary.LittleEndian.Uint32(data)), write: true})
	c.last = 0
	return nil
}

func (c *rigController) snapshot() []rigOp {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]rigOp(nil), c.ops...)
}

// rigDialer stands in for pm-service's inhibitor socket.
type rigDialer struct {
	mu       sync.Mutex
	attempts int
	opens    int
	closes   int
	fail     bool
	block    chan struct{}
	dialing  chan struct{}
}

func (d *rigDialer) dial(string, string, time.Duration) (net.Conn, error) {
	d.mu.Lock()
	d.attempts++
	block, dialing, fail := d.block, d.dialing, d.fail
	d.mu.Unlock()
	if dialing != nil {
		close(dialing)
	}
	if block != nil {
		<-block
	}
	if fail {
		return nil, errors.New("connection refused")
	}
	client, server := net.Pipe()
	go func() {
		_, _ = server.Write([]byte{0})
		_, _ = io.Copy(io.Discard, server)
		_ = server.Close()
	}()
	d.mu.Lock()
	d.opens++
	d.mu.Unlock()
	return &rigConn{Conn: client, d: d}, nil
}

func (d *rigDialer) counts() (attempts, opens, closes int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.attempts, d.opens, d.closes
}

type rigConn struct {
	net.Conn
	d    *rigDialer
	once sync.Once
}

func (c *rigConn) Close() error {
	c.once.Do(func() {
		c.d.mu.Lock()
		c.d.closes++
		c.d.mu.Unlock()
	})
	return c.Conn.Close()
}

func useRigDialer(t *testing.T) *rigDialer {
	t.Helper()
	d := &rigDialer{}
	old := dialInhibitor
	dialInhibitor = d.dial
	t.Cleanup(func() { dialInhibitor = old })
	return d
}

// buildRigReader builds a reader on rigController with every run-loop channel
// and Redis answering the vehicle hash; its FSM is not started.
func buildRigReader(t *testing.T) (*BatteryReader, *rigController) {
	t.Helper()
	return addRigReader(t, newRigService(t), 0)
}

func newRigService(t *testing.T) *Service {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	client := redis.NewClient(&redis.Options{Addr: "unused", MaxRetries: -1})
	client.AddHook(&admissionRedisHook{values: map[string]string{
		"vehicle/state": string(VehicleStateParked), "vehicle/seatbox:lock": "closed",
	}})
	client.AddHook(&absenceRedisHook{})
	t.Cleanup(func() { _ = client.Close() })
	config := &ServiceConfig{HeartbeatTimeout: 40 * time.Second, OffUpdateTime: 30 * time.Minute}
	return &Service{ctx: context.Background(), redis: client, config: config, logger: logger,
		stdLogger: log.New(io.Discard, "", 0)}
}

// addRigReader adds an active-role reader at index to s.
func addRigReader(t *testing.T, s *Service, index int) (*BatteryReader, *rigController) {
	t.Helper()
	logger := s.logger
	c := &rigController{uid: []byte{1, 2, 3, byte(4 + index)}}
	r := &BatteryReader{
		index:   index,
		service: s, ctx: s.ctx, logger: logger, hal: c,
		stopChan:         make(chan struct{}),
		restartChan:      make(chan struct{}, 1),
		vehicleStateChan: make(chan VehicleState, 1),
		seatboxLockChan:  make(chan bool, 1),
		enabledChan:      make(chan bool, 1),
		keepActiveChan:   make(chan struct{}, 1),
		roleChan:         make(chan roleUpdate, 1),
	}
	s.readers = append(s.readers, r)
	r.role.Store(BatteryRoleActive)
	r.enabled.Store(true)
	r.vehicleState.Store(VehicleStateParked)
	r.seatboxLockClosed.Store(true)
	r.latchedSeatboxLockClosed.Store(true)
	r.initializeFaultManagement()
	r.fsm = fsm.New(r, logger)
	t.Cleanup(func() {
		r.StopHeartbeatTimer()
		r.fresh.stopTimer()
		r.cleanupFaultManagement()
		r.releaseInhibitor()
	})
	return r, c
}

// newRigReader builds a rig reader and starts its FSM. Call it inside a
// synctest bubble.
func newRigReader(t *testing.T) (*BatteryReader, *rigController) {
	t.Helper()
	r, c := buildRigReader(t)
	startRigReader(t, r)
	return r, c
}

// startRigReader starts r's FSM. Call it inside a synctest bubble.
func startRigReader(t *testing.T, r *BatteryReader) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	if err := r.fsm.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		// Let an in-flight simulated discovery finish so the event loop exits.
		time.Sleep(10 * time.Second)
		// Taking the machine lock orders the event loop's writes before the
		// cleanup below.
		_ = r.fsm.State()
	})
}

// waitRigState advances virtual time in small steps until the FSM reaches state.
func waitRigState(t *testing.T, r *BatteryReader, state fsm.State, limit time.Duration) {
	t.Helper()
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if r.fsm.State() == state {
			return
		}
	}
	t.Fatalf("state = %s, want %s", r.fsm.State(), state)
}

// rigSpacingViolations lists operations less than BMSTimeCmd after the previous
// write, and SEATBOX_CLOSED following ON without a status read between them.
func rigSpacingViolations(ops []rigOp) []string {
	var violations []string
	var lastWrite time.Time
	afterOn := false
	for _, op := range ops {
		if !lastWrite.IsZero() && op.at.Sub(lastWrite) < BMSTimeCmd {
			violations = append(violations, fmt.Sprintf("%v %s after previous write", op, op.at.Sub(lastWrite)))
		}
		if !op.write {
			afterOn = false
			continue
		}
		if op.cmd == fsm.BMSCmdSeatboxClosed && afterOn {
			violations = append(violations, fmt.Sprintf("SEATBOX_CLOSED at %s after ON without status read", op.at))
		}
		afterOn = op.cmd == fsm.BMSCmdOn
		lastWrite = op.at
	}
	return violations
}
