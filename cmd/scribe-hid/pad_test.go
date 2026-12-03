package main

import "testing"

func TestIsPadNotebook(t *testing.T) {
	nb := ":2:app://com.lab126.notebookappmanager?ActionType=Open&CurrentPage=15&NotebookId=c50ada09%2Dbcf6%2D4d10%2Da43f%2D77737615766c&NotebookName=Notebook%206&ThumbnailPreference=CURRENT%5FPAGE&TotalPages=15"
	id := "c50ada09-bcf6-4d10-a43f-77737615766c"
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
