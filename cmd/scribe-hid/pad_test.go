package main

import "testing"

func TestIsPadNotebook(t *testing.T) {
	nb := ":2:app://com.lab126.notebookappmanager?ActionType=Open&CurrentPage=15&NotebookId=0a1b2c3d%2D4e5f%2D4a6b%2D8c7d%2D9e0f1a2b3c4d&NotebookName=Notebook%206&ThumbnailPreference=CURRENT%5FPAGE&TotalPages=15"
	id := "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
	cases := []struct {
		ctx, id string
		want    bool
	}{
		{nb, id, true},
		{nb, "", true},
		{nb, "00000000-0000-0000-0000-000000000000", false},
		{":0:app://com.lab126.KPPMainApp", id, false},
		{":0:app://com.lab126.KPPMainApp", "", false},
		{"", id, false},
	}
	for _, c := range cases {
		if got := isPadNotebook(c.ctx, c.id); got != c.want {
			t.Errorf("isPadNotebook(%.40q, %q) = %v", c.ctx, c.id, got)
		}
	}
}
