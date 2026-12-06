package main

import (
	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/notify"
	"github.com/gordonwei/victoria-gateway/pkg/rag"
)

// Adapters between renderAllSurfaces and the functions it renders, kept
// apart so the same rendering can be pointed at v1.18.0 (which has no
// language parameters) to regenerate the zh-TW golden.

func setMessageLang(m *notify.Message, lang string) { m.Lang = lang }

func callIssueBody(lang, label string, r aiops.SummarizeResult) string {
	return issueBody(lang, label, r)
}

func callFormatContext(lang string, recs []rag.Record) string {
	return rag.FormatContextInLanguage(lang, recs)
}

func callBatchMessage(lang string, groups, rows, skipped, badIDs int, failures []string) string {
	return batchMessage(lang, groups, rows, skipped, badIDs, failures)
}

func callSpanText(lang string, g rag.PendingGroup) string { return spanText(lang, g) }
