package notify

import (
	"encoding/json"
	"testing"
)

func TestInlineKeyboard_Rows(t *testing.T) {
	b, err := json.Marshal(inlineKeyboard([]Action{{Label: "a", Data: "1"}, {Label: "b", Data: "2"}, {Label: "c", Data: "3", Row: 1}}))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"inline_keyboard":[[{"callback_data":"1","text":"a"},{"callback_data":"2","text":"b"}],[{"callback_data":"3","text":"c"}]]}`
	if string(b) != want {
		t.Fatalf("got %s", b)
	}
}
