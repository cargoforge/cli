package sse

import (
	"strings"
	"testing"
)

func TestRead(t *testing.T) {
	stream := "retry: 3000\n\n: keep-alive\n\nevent: logs\nid: 4\ndata: {\"text\":\"a\"}\n\nevent: end\ndata: {\"reason\":\"bye\"}\n\nevent: logs\ndata: never\n\n"
	var got []Event
	err := Read(strings.NewReader(stream), func(e Event) bool {
		got = append(got, e)
		return e.Name != "end"
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "logs" || got[0].ID != "4" || got[0].Data != `{"text":"a"}` || got[1].Name != "end" {
		t.Errorf("events = %+v", got)
	}
}
