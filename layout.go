package messages

import (
	"context"
	"fmt"
	"html"
	"io"

	"github.com/epistemer/i18n"
)

// EmailLayout returns a Renderer that wraps an email's heading, body text, and optional monospace highlight
// (such as a sign-in code or action URL, always wrapped in <div dir="ltr">) in a minimal inline-styled HTML document
// whose <html lang dir> and <body dir> attributes follow i18n.Code(ctx).RTL.
// When appTitle is non-nil, appTitle.T(ctx) is rendered in the header brand line; when nil, the brand line is omitted (ADR 0004 F4).
func EmailLayout(appTitle i18n.Ter, heading, body, highlight string) Renderer {
	return RendererFunc(func(ctx context.Context, w io.Writer) error {
		loc := i18n.Code(ctx)
		lang := loc.Code
		if lang == "" {
			lang = "en"
		}
		dir := "ltr"
		if loc.RTL {
			dir = "rtl"
		}

		if _, err := fmt.Fprintf(w,
			`<!DOCTYPE html><html lang=%q dir=%q><head><meta charset="utf-8"><title>%s</title></head><body dir=%q style="font-family:sans-serif;margin:24px;color:#111827;"><div style="max-width:520px;margin:0 auto;border:1px solid #e5e7eb;border-radius:8px;padding:24px;">`,
			lang, dir, html.EscapeString(heading), dir,
		); err != nil {
			return err
		}

		if appTitle != nil {
			if _, err := fmt.Fprintf(w,
				`<div style="font-size:14px;color:#6b7280;margin-bottom:12px;">%s</div>`,
				html.EscapeString(appTitle.T(ctx)),
			); err != nil {
				return err
			}
		}

		if _, err := fmt.Fprintf(w,
			`<h1 style="font-size:20px;margin:0 0 16px;">%s</h1><p style="font-size:16px;line-height:1.5;margin:0 0 16px;">%s</p>`,
			html.EscapeString(heading),
			html.EscapeString(body),
		); err != nil {
			return err
		}

		if highlight != "" {
			if _, err := fmt.Fprintf(w,
				`<div dir="ltr" style="font-family:monospace;font-size:18px;background:#f3f4f6;padding:12px 16px;border-radius:6px;word-break:break-all;">%s</div>`,
				html.EscapeString(highlight),
			); err != nil {
				return err
			}
		}

		_, err := io.WriteString(w, `</div></body></html>`)
		return err
	})
}
