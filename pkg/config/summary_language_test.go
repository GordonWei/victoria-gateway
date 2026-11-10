package config

import (
	"slices"
	"testing"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
)

func TestValidate_SummaryLanguage(t *testing.T) {
	for _, lang := range []string{"", "zh-TW", "en"} {
		c := validConfig()
		c.SummaryLanguage = lang
		if err := c.Validate(); err != nil {
			t.Errorf("summary_language %q: %v", lang, err)
		}
	}
	for _, lang := range []string{"zh_TW", "english", "EN", "ja"} {
		c := validConfig()
		c.SummaryLanguage = lang
		wantErrContaining(t, c.Validate(), "summary_language \""+lang+"\" is not supported")
	}
}

func TestSummaryLanguagesMatchAiops(t *testing.T) {
	if !slices.Equal(summaryLanguages, aiops.SupportedLanguages) {
		t.Errorf("config accepts %v but aiops supports %v", summaryLanguages, aiops.SupportedLanguages)
	}
}
