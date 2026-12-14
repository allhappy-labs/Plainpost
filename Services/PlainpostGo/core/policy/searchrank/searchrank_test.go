package searchrank

import "testing"

func TestStemFoldsEnglishPluralsOnly(t *testing.T) {
	for word, want := range map[string]string{
		"orders": "order", "Orders": "Order", "invoices": "invoice", "matches": "match", "classes": "class",
		"wishes": "wish", "quizzes": "quizz", "deliveries": "deliver", "companies": "compan",
		// Too short once cut, or not a plural ending.
		"news": "news", "bags": "bags", "boxes": "boxes", "parties": "parties", "replies": "replies",
		"glass": "glass", "status": "status", "analysis": "analysis", "order": "order", "s": "s", "": "",
		// Not ASCII letters: left as typed.
		"cafés": "cafés", "k8s": "k8s", "замовлення": "замовлення",
	} {
		if got := Stem(word); got != want {
			t.Errorf("Stem(%q) = %q, want %q", word, got, want)
		}
	}
}

func TestWeightsSumToOne(t *testing.T) {
	if sum := RelevanceWeight + RecencyWeight + ProximityWeight; sum < 0.999999 || sum > 1.000001 {
		t.Errorf("weights sum to %v", sum)
	}
}

func TestFoldStripsDiacriticsOfASCIILettersOnly(t *testing.T) {
	for in, want := range map[string]string{
		"café": "cafe", "Crème Brûlée": "Creme Brulee", "naïve": "naive", "Ångström": "Angstrom",
		"cafe\u0301": "cafe", // decomposed input folds alike
		"Straße":     "Straße", "ǣsir": "ǣsir", "æsir": "æsir", "йога": "йога", "їжак": "їжак", "καφές": "καφές",
		"plain": "plain", "": "",
	} {
		if got := Fold(in); got != want {
			t.Errorf("Fold(%q) = %q, want %q", in, got, want)
		}
	}
}
