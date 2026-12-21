package browser

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestObservationAndRecovery(t *testing.T) {
	raw := `{"success":true,"data":{"observation":{"snapshot":{"kind":"full","tree":"ok"},"network":{"failed":[{"url":"https://site/path?secret=1","status":404}],"pending":["secret"],"pageErrors":[{"stack":"secret"}]}}}}`
	out, err := decodeResult(raw)
	if err != nil || strings.Contains(out, "secret") || !strings.Contains(out, "404") {
		t.Fatal(out, err)
	}
	reads := 0
	read := func(_ context.Context, _ string, args []string) (string, error) {
		if args[0] != "snapshot" {
			t.Fatal("unexpected retry", args)
		}
		reads++
		return `{"snapshot":"fresh"}`, nil
	}
	for _, r := range []string{out, `{"refsValid":true}`} {
		got, err := observeResult(t.Context(), read, nil, "back", "", r, false)
		if err != nil || got != r || reads != 0 {
			t.Fatal(got, err)
		}
	}
	if got, err := observeResult(t.Context(), read, nil, "click", "auto", out, false); err != nil || got != out || reads != 0 {
		t.Fatal(got, err)
	}
	got, err := observeResult(t.Context(), read, nil, "forward", "", `{"refsValid":false}`, false)
	if err != nil || reads != 1 || !strings.Contains(got, "fresh") {
		t.Fatal(got, err)
	}
	_, err = decodeResult(`{"success":false,"error":"Unknown ref: e7"}`)
	_, err = recoverRef(t.Context(), read, nil, err)
	if err == nil || !strings.Contains(err.Error(), "fresh") || reads != 2 {
		t.Fatal(err)
	}
	_, err = decodeResult(`{"success":false,"type":"session_limit","error":"secret peer"}`)
	var failure *browserError
	if !errors.As(err, &failure) || failure.code != "session_limit" || strings.Contains(err.Error(), "secret") {
		t.Fatal(err)
	}
}

func TestFlowOutlineOmitsPrivateData(t *testing.T) {
	out, err := flowOutline(`{"steps":[{"command":"navigate https://secret/","url":"secret","ok":true},{"command":"fill secret"},{"command":"click secret"},{"command":"unknown-secret"}]}`)
	if err != nil || strings.Contains(out, "secret") || !strings.Contains(out, "fill") {
		t.Fatal(out, err)
	}
}
