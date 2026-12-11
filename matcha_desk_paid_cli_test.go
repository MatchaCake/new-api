package main

import "testing"

func TestMatchaDeskBackfillRejectsConflictingModesBeforeOpeningDatabase(t *testing.T) {
	for _, args := range [][]string{
		{"--dry-run", "--prepare"},
		{"--dry-run", "--apply"},
		{"--epay-receipts", "unused.jsonl"},
		{"--apply", "unexpected-argument"},
	} {
		if code := runMatchaDeskPaidBackfill(args); code != 2 {
			t.Errorf("modes %v: got exit %d, want 2", args, code)
		}
	}
}
