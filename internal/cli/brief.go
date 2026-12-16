package cli

import (
	"context"
	"io"
	"time"

	"github.com/GilbertXD/CSM/internal/executor/audit"
	"github.com/GilbertXD/CSM/internal/executor/pluginhost"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

type lastVerification struct {
	Mode registry.VerificationMode `json:"mode"`
	OK   bool                      `json:"ok"`
	At   time.Time                 `json:"at"`
}

type briefAudit struct {
	AuditStatus        string                   `json:"audit_status"`
	BasicUsable        bool                     `json:"basic_usable"`
	CompletenessOK     bool                     `json:"completeness_ok"`
	CompletenessStatus audit.CompletenessStatus `json:"completeness_status"`
	Verified           int                      `json:"verified"`
	Unimplemented      int                      `json:"unimplemented"`
	Unknown            int                      `json:"unknown"`
	Failed             int                      `json:"failed"`
}

type briefExecutor struct {
	Supported map[string]bool   `json:"supported"`
	Name      string            `json:"name"`
	Simulated bool              `json:"simulated"`
	Summary   string            `json:"summary"`
	Limits    []string          `json:"limits,omitempty"`
	Last      *lastVerification `json:"last_verification,omitempty"`
	Audit     *briefAudit       `json:"audit,omitempty"`
}

// Never invoke an adapter here. Both records are historical, and a different
// selection may have different constraints even on the same installation.
func (app application) listBrief(ctx context.Context, cfg runtimeConfig, stdout, stderr io.Writer) int {
	items := []briefExecutor{}
	for _, reg := range app.registry.List() {
		item := briefExecutor{Name: reg.Name, Simulated: reg.Simulated, Summary: reg.Summary}
		if !reg.Capabilities.SessionResume {
			item.Limits = append(item.Limits, "new sessions only")
		}
		if !reg.Capabilities.PausedLimit {
			item.Limits = append(item.Limits, "no quota pause")
		}
		if reg.Plugin != nil {
			if rec, err := app.plugins.LoadVerification(ctx, reg.Name); err == nil && rec.Plugin.ManifestSHA256 == reg.Plugin.ManifestSHA256 {
				item.Last = &lastVerification{rec.Mode, rec.Summary.OK, rec.VerifiedAt}
			}
			if p, err := app.plugins.LatestPolicy(ctx, reg.Name); err == nil && p.Description != nil {
				d := p.Description
				if d.Model.Mode == "fixed" {
					item.Limits = append(item.Limits, "fixed model "+d.Model.Values[0])
				}
				if d.Effort.Mode == "unsupported" && len(d.EffortByModel) == 0 {
					item.Limits = append(item.Limits, "no effort override")
				}
			}
		}
		rawCfg := reg.DefaultConfig()
		if configured, ok := cfg.Executors[reg.Name]; ok && len(configured) > 0 {
			rawCfg = configured
		}
		auditReport := app.evaluateStaticAudit(ctx, reg, rawCfg, registry.AuthSelector{}, nil, "")
		c := auditReport.Completeness
		item.Supported = map[string]bool{}
		for _, cap := range auditReport.Capabilities.Entries {
			item.Supported[cap.Capability] = c.BasicUsable && c.AuditStatus == "audited" && cap.Status == audit.StatusVerified
			for _, sub := range cap.Subtypes {
				item.Supported[cap.Capability+"."+sub.Name] = c.BasicUsable && c.AuditStatus == "audited" && sub.Status == audit.StatusVerified
			}
		}
		item.Supported["write_isolation"] = c.BasicUsable && c.AuditStatus == "audited" && hostWrites(reg)
		if reg.Plugin != nil && !hostWrites(reg) {
			item.Limits = append(item.Limits, "user authorization required for weak isolation")
		}
		item.Audit = &briefAudit{
			AuditStatus:        c.AuditStatus,
			BasicUsable:        c.BasicUsable,
			CompletenessOK:     c.OK,
			CompletenessStatus: c.Status,
			Verified:           len(c.Verified),
			Unimplemented:      len(c.Unimplemented),
			Unknown:            len(c.Unknown),
			Failed:             len(c.Failed),
		}
		items = append(items, item)
	}
	return reportJSON(stdout, stderr, struct {
		Executors   []briefExecutor         `json:"executors"`
		Diagnostics []pluginhost.Diagnostic `json:"plugin_diagnostics,omitempty"`
		Note        string                  `json:"note"`
	}{items, app.pluginDiagnostics, "Static summary and last local evidence. Use run --dry-run for a specific selection."})
}
