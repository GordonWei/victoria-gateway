package config

import (
	"slices"
	"testing"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/i18n"
)

func TestValidate_SummaryLanguage(t *testing.T) {
	for _, lang := range []string{"", "zh-TW", "zh-CN", "en"} {
		c := validConfig()
		c.SummaryLanguage = lang
		if err := c.Validate(); err != nil {
			t.Errorf("summary_language %q: %v", lang, err)
		}
	}
	for _, lang := range []string{"zh_TW", "english", "EN", "ja", "zh-cn", "zh_CN", "zh-Hans"} {
		c := validConfig()
		c.SummaryLanguage = lang
		wantErrContaining(t, c.Validate(), "summary_language \""+lang+"\" is not supported")
	}
}

func TestSummaryLanguagesMatchAiops(t *testing.T) {
	if !slices.Equal(summaryLanguages, aiops.SupportedLanguages) {
		t.Errorf("config accepts %v but aiops supports %v", summaryLanguages, aiops.SupportedLanguages)
	}
	if !slices.Equal(summaryLanguages, i18n.Supported) {
		t.Errorf("config accepts %v but i18n has tables for %v", summaryLanguages, i18n.Supported)
	}
}
