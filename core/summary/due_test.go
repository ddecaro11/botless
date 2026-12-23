package summary

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestDue(t *testing.T) {
	day := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC) // Wednesday
	for in, want := range map[string]string{
		"2027-01-08": "2027-01-08", "Venerdì": "2026-12-25", "wednesday": "2026-12-30", "domani": "2026-12-24",
		"Fine del mese": "2026-12-31", "presto": "", "": "", "2026-13-40": "",
	} {
		if got := due(in, day); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestLanguageCode(t *testing.T) {
	for in, want := range map[string]string{"it": "it", "Italian": "it", "en-US": "en", "PT": "pt", "boh!": ""} {
		if got := code(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

// Models write the fields in the order of the schema.
func TestSchemaOrder(t *testing.T) {
	b, err := json.Marshal(schema())
	if err != nil {
		t.Fatal(err)
	}
	last := -1
	for _, k := range []string{`"speakers":`, `"overview":`, `"decisions":`, `"action_items":`, `"owner":`, `"due_date":`, `"follow_up_email":`} {
		i := strings.Index(string(b), k)
		if i <= last {
			t.Errorf("%s out of order", k)
		}
		last = i
	}
}
