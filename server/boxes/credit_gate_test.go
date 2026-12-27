package boxes

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestNoCreditsMessage: the message when starting a new box is refused for credits begins with the account service's insufficient-credits text (the only credit check),
// and states how long boxes frozen for credits are kept (24 hours from the freeze) when there are any; it doesn't send people to top up in an app.
func TestNoCreditsMessage(t *testing.T) {
	kept := time.Date(2026, 9, 25, 10, 0, 0, 0, time.FixedZone("TPE", 8*3600))
	const said = "INSUFFICIENT_CREDITS: Credits 不足，當前餘額: -3.00"
	cases := []struct {
		gate CreditGate
		want []string
	}{
		{CreditGate{Message: said, KeptUntil: kept}, []string{"keep /work intact until 2026-09-25T02:00:00Z", "24 hours after they froze", "reclaimed then unless credits are added"}},
		{CreditGate{Message: said}, nil},
	}
	for _, c := range cases {
		msg := NoCreditsMessage(c.gate)
		if !strings.HasPrefix(msg, said) || strings.Contains(strings.ToLower(msg), "top up") {
			t.Fatalf("message must use the account service's insufficient-credits text and not send people to top up in an app: %q", msg)
		}
		for _, w := range c.want {
			if !strings.Contains(msg, w) {
				t.Fatalf("message for %+v must contain %q: %q", c.gate, w, msg)
			}
		}
		if len(c.want) == 0 && strings.Contains(msg, "until") {
			t.Fatalf("no box frozen for credits, so no time should be stated: %q", msg)
		}
	}
	if msg := NoCreditsMessage(CreditGate{}); !strings.HasPrefix(msg, "INSUFFICIENT_CREDITS") || strings.Contains(strings.ToLower(msg), "top up") {
		t.Fatalf("without a message from the account service it still starts with the insufficient-credits prefix: %q", msg)
	}
}

// TestStartRefusedWithoutCredits: when the credit gate refuses, sandbox_start returns 402 with the account service's message, and REST returns the same status with {"error": message};
// boxes already running are unaffected (the gate only covers starting new ones).
func TestStartRefusedWithoutCredits(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	p, key := seedTenant(t, h.pool, "tenant-broke", PlanFree, 1090)
	const said = "INSUFFICIENT_CREDITS: 餘額已跌破下限，當前餘額: -500.00"
	h.svc.canStartBox = func(_ context.Context, tenantID string, _ bool) (CreditGate, error) {
		if tenantID != p.TenantID {
			t.Errorf("credit gate asked about the wrong tenant: %s", tenantID)
		}
		return CreditGate{Message: said}, nil
	}
	_, err := h.svc.Start(ctx, p, StartRequest{})
	var ue *UserError
	if !errors.As(err, &ue) || ue.Status != http.StatusPaymentRequired || ue.Msg != said {
		t.Fatalf("want 402 with the account service's message: %v", err)
	}
	code, body := h.call(h.rest, http.MethodPost, "/v1/boxes", key, []byte(`{}`), nil)
	if code != http.StatusPaymentRequired || !strings.Contains(body, "INSUFFICIENT_CREDITS") || !strings.Contains(body, `"error"`) {
		t.Fatalf("REST must return 402 {error}: %d %s", code, body)
	}
	h.svc.canStartBox = func(context.Context, string, bool) (CreditGate, error) { return CreditGate{}, errors.New("db down") }
	if _, err := h.svc.Start(ctx, p, StartRequest{}); err == nil || errors.As(err, &ue) {
		t.Fatalf("credit gate failing to read the balance must be an internal error, not 402: %v", err)
	}
}

// TestEmployeeBoxIsMarked: boxes opened with a staff token (Principal.Employee) are recorded as employee and the credit gate gets true;
// boxes a person opens record false and the gate gets false (people are free; main's startGate always allows them). Cold-launched boxes get the same column from InsertCold.
func TestEmployeeBoxIsMarkedAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	human, _ := seedTenant(t, h.pool, "tenant-human", PlanMax, 1091)
	employee, _ := seedTenant(t, h.pool, "tenant-employee", PlanMax, 1092)
	employee.Employee = true
	var asked []bool
	h.svc.canStartBox = func(_ context.Context, _ string, emp bool) (CreditGate, error) {
		asked = append(asked, emp)
		return CreditGate{Allowed: true}, nil
	}
	for _, p := range []Principal{human, employee} {
		asked = nil
		h.spare()
		b, err := h.svc.Start(ctx, p, StartRequest{})
		if err != nil {
			t.Fatalf("%s: %v", p.TenantID, err)
		}
		got, err := h.store.Get(ctx, b.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Employee != p.Employee || len(asked) != 1 || asked[0] != p.Employee {
			t.Fatalf("%s: box employee=%v, credit gate got %v, want %v", p.TenantID, got.Employee, asked, p.Employee)
		}
	}
	id, key := NewBoxID(), NewSceneKey()
	cold := &Box{ID: id, TenantID: employee.TenantID, Status: StatusClaimed, Lifecycle: LifecycleSpot, SceneKey: key, SceneHost: SceneHost(id, key, h.svc.Domain()),
		BoxToken: NewBoxToken(), Services: []ServiceSpec{}, SecretNames: []string{}, Toolchains: []string{}, Size: 1, Employee: true}
	if err := h.store.InsertCold(ctx, cold); err != nil {
		t.Fatal(err)
	}
	if got, err := h.store.Get(ctx, id); err != nil || !got.Employee {
		t.Fatalf("a cold-launched employee box must record employee: %+v %v", got, err)
	}
}
