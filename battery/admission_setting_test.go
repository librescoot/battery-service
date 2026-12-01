package battery

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"battery-service/battery/fsm"

	"github.com/redis/go-redis/v9"
)

// Only HGET is needed to exercise setting and voltage gates without hardware.
type admissionRedisHook struct {
	values map[string]string
	err    error
}

func (h *admissionRedisHook) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		return nil, errors.New("unexpected Redis connection")
	}
}

func (h *admissionRedisHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		args := cmd.Args()
		if cmd.Name() != "hget" || len(args) != 3 {
			return fmt.Errorf("unexpected Redis command: %v", args)
		}
		result := cmd.(*redis.StringCmd)
		if h.err != nil {
			result.SetErr(h.err)
			return h.err
		}
		value, ok := h.values[fmt.Sprint(args[1])+"/"+fmt.Sprint(args[2])]
		if !ok {
			result.SetErr(redis.Nil)
			return redis.Nil
		}
		result.SetVal(value)
		return nil
	}
}

func (h *admissionRedisHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func admissionSettingService(t *testing.T, values map[string]string) (*Service, *admissionRedisHook) {
	t.Helper()
	hook := &admissionRedisHook{values: values}
	client := redis.NewClient(&redis.Options{Addr: "unused"})
	client.AddHook(hook)
	t.Cleanup(func() { _ = client.Close() })
	s := &Service{
		ctx: context.Background(), redis: client,
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		config: &ServiceConfig{},
		batteryConfig: &BatteryConfiguration{Readers: []BatteryReaderConfig{
			{Index: 0, Role: BatteryRoleActive, Enabled: true},
			{Index: 1, Role: BatteryRoleInactive, Enabled: true},
		}},
	}
	s.config.MaxVoltageDelta.Store(DefaultMaxVoltageDeltaMV)
	s.readers = []*BatteryReader{
		{index: 0, service: s, ctx: s.ctx, logger: s.logger, roleChan: make(chan roleUpdate, 1)},
		{index: 1, service: s, ctx: s.ctx, logger: s.logger, roleChan: make(chan roleUpdate, 1)},
	}
	s.readers[0].role.Store(BatteryRoleActive)
	s.readers[1].role.Store(BatteryRoleInactive)
	return s, hook
}

// queuedRole returns the role update waiting for the reader's run loop.
func queuedRole(t *testing.T, r *BatteryReader) roleUpdate {
	t.Helper()
	select {
	case u := <-r.roleChan:
		return u
	default:
		t.Fatal("no role update queued")
		return roleUpdate{}
	}
}

func TestExperimentalAdmissionRequiresExplicitOptIn(t *testing.T) {
	for _, value := range []string{"", "false", "true", "TRUE", "1", "invalid"} {
		t.Run(value, func(t *testing.T) {
			values := map[string]string{"settings/scooter.dual-battery": "true"}
			if value != "" {
				values["settings/experimental.battery.dual-pack-admission"] = value
			}
			s, _ := admissionSettingService(t, values)
			s.loadAdmissionSetting()
			s.loadDualBatterySetting()
			if s.admission == nil || !s.admission.sampling.enabled {
				t.Fatal("mandatory paired voltage guard was disabled")
			}
			if s.admission.conservative != (value == "true") {
				t.Fatalf("conservative qualification enabled for value %q: %t", value, s.admission.conservative)
			}
			if u := queuedRole(t, s.readers[1]); u.role != BatteryRoleActive {
				t.Fatal("dual-battery role was not loaded")
			}
			if !s.admission.coordinated || s.readers[1].admitCommand(fsm.BMSCmdOn, time.Now()) {
				t.Fatal("dual-battery activation allowed without fresh observations")
			}
		})
	}
}

func TestExperimentalAdmissionReadFailureStaysDisabled(t *testing.T) {
	s, hook := admissionSettingService(t, nil)
	hook.err = errors.New("Redis unavailable")
	s.loadAdmissionSetting()
	if s.admission == nil || !s.admission.sampling.enabled || s.admission.conservative {
		t.Fatal("read failure must retain the baseline guard without enabling the experiment")
	}
}

func TestNonExperimentalStartupAndRoleChangeVoltageGate(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			s, _ := admissionSettingService(t, map[string]string{
				"settings/experimental.battery.dual-pack-admission": fmt.Sprint(enabled),
				"settings/scooter.dual-battery":                     "true",
				"battery:0/voltage":                                 "55000", "battery:1/voltage": "51000",
			})
			s.loadAdmissionSetting()
			s.loadDualBatterySetting()
			want := BatteryRoleActive
			if u := queuedRole(t, s.readers[1]); u.role != want {
				t.Fatalf("startup role = %v, want %v", u.role, want)
			}
			s.batteryConfig.Readers[1].Role = BatteryRoleInactive
			s.handleDualBatterySettingChange()
			if u := queuedRole(t, s.readers[1]); u.role != want {
				t.Fatalf("reloaded role = %v, want %v", u.role, want)
			}
		})
	}
}
