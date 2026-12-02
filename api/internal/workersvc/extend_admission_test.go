package workersvc

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// failingCapSettings is a health-settings source whose extension-cap read fails.
type failingCapSettings struct {
	fakeHealthSettings
	err error
}

func (f failingCapSettings) RunExtensionCapSeconds(context.Context) (int, error) { return 0, f.err }

// extendAdmission is the one admission both `extend` arms of submitInputForRun run before their
// write (the generic arm and the budget_exhausted wall park's). The table pins the order of its
// refusals: a malformed body before the cap is read, a failed cap read as it is, a disabled cap
// before an over-cap request, an over-cap request before an over-room one, and the refusal text a
// run snapshot chooses (extendRefusal).
func TestExtendAdmissionRefusalOrder(t *testing.T) {
	// room = MaxRunWallSeconds - 72h reserve - 1800 finalize allowance - extension (testParams).
	const baseline = MaxRunWallSeconds - 72*3600 - 1800
	capErr := errors.New("settings are unreachable")
	issue := store.Run{Kind: runkind.Issue, Status: "running"}
	tightRoom := store.Run{Kind: runkind.Issue, Status: "running", BudgetExtensionSeconds: baseline - 1000}

	for _, tc := range []struct {
		name     string
		settings Settings
		run      store.Run
		body     string
		want     error
		wantSecs int
		wantCap  int
	}{
		{"a body under the floor is refused before the cap is read", failingCapSettings{err: capErr}, issue, "59", ErrInvalidExtension, 0, 0},
		{"a non-numeric body is refused before the cap is read", failingCapSettings{err: capErr}, issue, "abc", ErrInvalidExtension, 0, 0},
		{"an empty body is refused before the cap is read", failingCapSettings{err: capErr}, issue, "  ", ErrInvalidExtension, 0, 0},
		{"a body over int32 is refused before the cap is read", failingCapSettings{err: capErr}, issue, "2147483648", ErrInvalidExtension, 0, 0},
		{"a failed cap read is returned as it is", failingCapSettings{err: capErr}, issue, "3600", capErr, 0, 0},
		{"no settings reader disables extending", nil, issue, "3600", ErrExtendDisabled, 0, 0},
		{"a cap of zero disables extending", fakeHealthSettings{runExtensionCap: 0}, issue, "3600", ErrExtendDisabled, 0, 0},
		{"disabled extending wins over an over-cap request", fakeHealthSettings{runExtensionCap: 0}, tightRoom, "999999", ErrExtendDisabled, 0, 0},
		{"an over-cap request is a cap violation", fakeHealthSettings{runExtensionCap: 3600}, issue, "3660", ErrExtensionCapExceeded, 0, 0},
		{"over the cap and over the room is the cap violation", fakeHealthSettings{runExtensionCap: 3600}, tightRoom, "7200", ErrExtensionCapExceeded, 0, 0},
		{"within the cap but over the room is the limit", fakeHealthSettings{runExtensionCap: 57600}, tightRoom, "1001", ErrExtensionLimitReached, 0, 0},
		{"a refusal on a run with no wall clock is worded for that run", fakeHealthSettings{runExtensionCap: 3600}, store.Run{Kind: runkind.Issue, Status: "running", Interactive: true}, "3660", ErrExtendNotTimed, 0, 0},
		{"a refusal on a terminal run is worded for that run", fakeHealthSettings{runExtensionCap: 3600}, store.Run{Kind: runkind.Issue, Status: "completed"}, "3660", ErrRunTerminal, 0, 0},
		{"the floor is admitted", fakeHealthSettings{runExtensionCap: 3600}, issue, "60", nil, 60, 3600},
		{"a padded body is admitted", fakeHealthSettings{runExtensionCap: 57600}, issue, " 3600 ", nil, 3600, 57600},
		{"the cap itself is admitted", fakeHealthSettings{runExtensionCap: 3600}, issue, "3600", nil, 3600, 3600},
		{"exactly the room is admitted", fakeHealthSettings{runExtensionCap: 57600}, tightRoom, "1000", nil, 1000, 57600},
		{"a frozen wall above the reserve narrows the room", fakeHealthSettings{runExtensionCap: 57600},
			store.Run{Kind: runkind.Issue, Status: "running", BudgetWallSeconds: pgtype.Int4{Int32: MaxRunWallSeconds - 1800 - 59, Valid: true}}, "60", ErrExtensionLimitReached, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := New(nil, nil, testParams())
			if tc.settings != nil {
				svc.SetHealthSettings(tc.settings)
			}
			secs, capSeconds, err := svc.extendAdmission(context.Background(), tc.run, tc.body)
			if tc.want == nil {
				if err != nil || secs != tc.wantSecs || capSeconds != tc.wantCap {
					t.Fatalf("extendAdmission(%q) = %d, %d, %v; want %d, %d, nil", tc.body, secs, capSeconds, err, tc.wantSecs, tc.wantCap)
				}
				return
			}
			if !errors.Is(err, tc.want) || secs != 0 || capSeconds != 0 {
				t.Fatalf("extendAdmission(%q) = %d, %d, %v; want 0, 0 and %v", tc.body, secs, capSeconds, err, tc.want)
			}
		})
	}
}
