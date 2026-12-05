package pipeline

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestAutoChunkNotes(t *testing.T) {
	for _, c := range []struct{ out, want int }{{1500, 75}, {2000, 106}, {3000, 168}, {100, 10}, {8000, 200}} {
		if got := AutoChunkNotes(c.out); got != c.want {
			t.Errorf("AutoChunkNotes(%d) = %d, want %d", c.out, got, c.want)
		}
	}
}

func TestNoteRefs(t *testing.T) {
	var tp mapTopic
	if err := json.Unmarshal([]byte(`{"note_ids":[1,"2","[3]","n:4",5.0,"atyb3efs",null,true]}`), &tp); err != nil {
		t.Fatal(err)
	}
	byRef := map[string]string{"1": "a", "2": "b", "3": "c", "4": "d", "5": "e"}
	got := resolveRefs(tp.NoteIDs, byRef)
	want := []string{"a", "b", "c", "d", "e", "atyb3efs"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q want %q", got, want)
	}
}
