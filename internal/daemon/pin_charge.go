package daemon

import (
	"fmt"
	"os"
	"strings"

	"aira/internal/runner"
)

// Unified booking-vs-cap configuration: decouples a lease's admission booking
// (waiter.charge via ledgerCharge()) from its hard containment cap
// (waiter.reserve, written as memory.max).

type pinChargeMode string

const (
	pinChargeOff     pinChargeMode = "off"
	pinChargeObserve pinChargeMode = "observe"
	pinChargeEnforce pinChargeMode = "enforce"

	pinChargeFactorDefault       = runner.PinChargeFactorDefaultPercent
	pinChargeFloor         int64 = 1 << 20
)

func pinChargeModeFromEnv() (pinChargeMode, error) {
	mode := pinChargeMode(strings.TrimSpace(os.Getenv("AIRA_DAEMON_PIN_CHARGE_MODE")))
	if mode == "" {
		return pinChargeOff, nil
	}
	switch mode {
	case pinChargeOff, pinChargeObserve, pinChargeEnforce:
		return mode, nil
	default:
		return "", fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_PIN_CHARGE_MODE must be off, observe, or enforce")
	}
}

func pinChargeConfigFromEnv() (pinChargeMode, int64, error) {
	mode, err := pinChargeModeFromEnv()
	if err != nil {
		return "", 0, err
	}
	if mode == pinChargeOff {
		return mode, pinChargeFactorDefault, nil
	}
	raw := strings.TrimSpace(os.Getenv("AIRA_DAEMON_PIN_CHARGE_FACTOR"))
	if raw == "" {
		return mode, pinChargeFactorDefault, nil
	}
	percent, ok := runner.ParsePinChargeFactor(raw)
	if !ok {
		return "", 0, fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_PIN_CHARGE_FACTOR must be a decimal from 0.5 to 1 with at most two places, such as 0.8")
	}
	return mode, percent, nil
}

// discountedPinCharge returns ceil(pin * percent / 100) clamped to
// [pinChargeFloor, pin].
func discountedPinCharge(pin, percent int64) int64 {
	if pin <= pinChargeFloor || percent >= 100 || percent <= 0 || pin > admitMaxReserve {
		return pin
	}
	charge := (pin*percent + 99) / 100
	if charge < pinChargeFloor {
		charge = pinChargeFloor
	}
	if charge > pin {
		charge = pin
	}
	return charge
}

// pinChargeFor returns the booking for a discountable operator pin on this
// daemon (discounted only in enforce mode outside ci-shim).
func (s *Server) pinChargeFor(discountable bool, reserve int64) int64 {
	if !discountable || s.pinChargeMode != pinChargeEnforce || s.shimMode() {
		return reserve
	}
	return discountedPinCharge(reserve, s.pinChargePercent)
}

// admitBookingFor computes the unified ledger booking (expected working set)
// decoupled from the hard containment cap (reserve):
//   - ci-shim mode has no live anon signal and always books reserve.
//   - discountable operator pins use pinChargeFor when enforce is enabled.
//   - history-estimated jobs with clean anon peaks (and no OOM on record) book
//     their observed anon working set (clamped to [pinChargeFloor, reserve]),
//     keeping the 1.20x+ margin strictly in the hard cap (memory.max).
func (s *Server) admitBookingFor(request admitRequest, reserve int64) int64 {
	if s.shimMode() || reserve <= pinChargeFloor {
		return reserve
	}
	if request.discountable {
		return s.pinChargeFor(true, reserve)
	}
	if !request.pinned && !request.exclusive && request.parentScopeID == "" && request.stats.OOMCount == 0 {
		booking := int64(0)
		if request.stats.CleanAnonSampleCount > 0 && request.stats.MaxCleanAnonPeak > 0 {
			booking = request.stats.MaxCleanAnonPeak
		}
		if request.stats.SampleCount < 3 && request.familyStats.SampleCount >= 3 && request.familyStats.OOMCount == 0 &&
			request.familyStats.CleanAnonSampleCount > 0 && request.familyStats.MaxCleanAnonPeak > booking {
			booking = request.familyStats.MaxCleanAnonPeak
		}
		if booking > 0 {
			if booking < pinChargeFloor {
				booking = pinChargeFloor
			}
			if booking < reserve {
				return booking
			}
		}
	}
	return reserve
}

// admitGrantCharge echoes charge on the wire whenever the grant's ledger
// booking is strictly below its hard cap from either discountable operator pins
// or history-derived grant-time working-set bookings (never post-grant --resize).
func admitGrantCharge(waiter *admitWaiter) int64 {
	if waiter == nil || !waiter.discounted() {
		return 0
	}
	if !waiter.discountable && waiter.grantCharge <= 0 {
		return 0
	}
	return waiter.ledgerCharge()
}

// bookingField encodes booking as 0 when it equals reserve, else booking.
func bookingField(booking, reserve int64) int64 {
	if booking >= reserve || booking < 0 {
		return 0
	}
	return booking
}
