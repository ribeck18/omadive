package agent

import "testing"

func TestIrreversibleTextHarmlessReadings(t *testing.T) {
	for _, s := range []string{
		"Order history", "open my order history", "Format text bold", "format the selected text as italic",
		"Remove filter", "removing filters",
	} {
		if hasIrreversibleText(s) {
			t.Errorf("%q should not force a close-up", s)
		}
	}
	for _, s := range []string{
		"Order", "Place order", "Pay for order history", "Submit order history", "Order now",
		"Format", "Format disk", "Format USB drive", "Format text on the SD card", "Format my laptop",
		"Remove", "Remove account", "Remove filter and delete the file", "Delete filter",
	} {
		if !hasIrreversibleText(s) {
			t.Errorf("%q must still force a close-up", s)
		}
	}
}
