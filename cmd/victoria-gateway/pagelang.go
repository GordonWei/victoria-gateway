package main

import (
	"html/template"

	"github.com/gordonwei/victoria-gateway/pkg/i18n"
)

// pageTemplates is one web page's template parsed once per language.
// The zh-TW one is parsed from the source exactly as written, so a
// default gateway serves the same page v1.18.0 did; the others are the
// same source with its Chinese text swapped through i18n's tables.
type pageTemplates map[string]*template.Template

// pageSources records every page template source, for the test that
// checks each language's table covers all of their text.
var pageSources = map[string]string{}

func newPageTemplates(name, src string) pageTemplates {
	pageSources[name] = src
	out := pageTemplates{}
	for _, lang := range i18n.Supported {
		out[lang] = template.Must(template.New(name).Parse(i18n.LocalizeTemplate(lang, src)))
	}
	return out
}

// For returns lang's template; "" (and anything unsupported, which config
// validation rejects) gets zh-TW.
func (p pageTemplates) For(lang string) *template.Template {
	if t, ok := p[lang]; ok {
		return t
	}
	return p[i18n.ZhTW]
}
