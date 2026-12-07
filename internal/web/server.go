package web

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"html/template"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/craicoverflow/taxman/internal/aliases"
	"github.com/craicoverflow/taxman/internal/audit"
	"github.com/craicoverflow/taxman/internal/classify"
	"github.com/craicoverflow/taxman/internal/engine"
	"github.com/craicoverflow/taxman/internal/fx"
	"github.com/craicoverflow/taxman/internal/ingest"
	"github.com/craicoverflow/taxman/internal/ingest/etrade"
	"github.com/craicoverflow/taxman/internal/ingest/interest"
	"github.com/craicoverflow/taxman/internal/ingest/manualtrade"
	"github.com/craicoverflow/taxman/internal/ledger"
	"github.com/craicoverflow/taxman/internal/prices"
	"github.com/craicoverflow/taxman/internal/tickers"
	"github.com/craicoverflow/taxman/internal/valuations"
)

// maxUploadSize bounds how much of a multipart upload is buffered in
// memory before parsing. CSV statements are small; this is generous
// headroom, not a real capacity limit.
const maxUploadSize = 32 << 20 // 32 MiB

// interestBatchRows is how many blank date/amount rows the "Log
// interest payments" grid renders to start. It's one — the common
// case is logging a single credit — and the "Add row" button clones
// more when a batch is wanted. Blank rows are ignored on submit, so
// this is purely the initial count.
const interestBatchRows = 1

// appCSS is the whole UI stylesheet, embedded so the binary still needs
// no build step and no filesystem at runtime. Served verbatim at
// /static/app.css by handleStaticCSS.
//
//go:embed static/app.css
var appCSS string

// cssVersion is a short fingerprint of appCSS, appended to the
// stylesheet link as ?v=… (see pageShell). Because the URL changes
// whenever the embedded CSS changes, a browser refetches the new
// stylesheet immediately instead of serving a stale cached copy for
// up to the Cache-Control lifetime — the reason a CSS-only change
// could look like it "didn't take" after a rebuild.
var cssVersion = func() string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(appCSS))
	return strconv.FormatUint(uint64(h.Sum32()), 36)
}()

// Server serves the taxman dashboard over HTTP. See SPEC.md §7.
type Server struct {
	conn          *sql.DB
	ledgerStore   *ledger.Store
	classifyStore *classify.Store
	auditStore    *audit.Store
	tickerStore   *tickers.Store
	aliasStore    *aliases.Store
	valuesStore   *valuations.Store

	// quoter fetches live market prices for the portfolio page; rate
	// converts a quote's native currency to euro. Both are seams for
	// tests: NewServer wires the real HTTP client and fx.Rate, and
	// internal web tests overwrite these fields with fakes so no test
	// touches the network or depends on the embedded FX file's age.
	quoter    prices.Quoter
	historian prices.Historian // daily closes for the portfolio trend chart
	rate      func(currency string, on time.Time) (decimal.Decimal, error)
}

// NewServer wraps an already-migrated *sql.DB. Callers are
// responsible for having run db.Up beforehand (see internal/db).
func NewServer(conn *sql.DB) *Server {
	priceCache := prices.NewSQLiteCache(conn)
	quoter := prices.NewHTTPQuoter(prices.WithCache(priceCache), prices.WithHistoryCache(priceCache))
	return &Server{
		conn:          conn,
		ledgerStore:   ledger.NewStore(conn),
		classifyStore: classify.NewStore(conn),
		auditStore:    audit.NewStore(conn),
		tickerStore:   tickers.NewStore(conn),
		aliasStore:    aliases.NewStore(conn),
		valuesStore:   valuations.NewStore(conn),
		quoter:        quoter,
		historian:     quoter,
		rate:          fx.Rate,
	}
}

// Handler returns the http.Handler serving every route this Server
// exposes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleDashboard)
	mux.HandleFunc("/audit/", s.handleAuditDetail)
	mux.HandleFunc("/valuations", s.handleValuation)
	mux.HandleFunc("/import", s.handleImport)
	mux.HandleFunc("/classify", s.handleClassify)
	mux.HandleFunc("/interest", s.handleInterest)
	mux.HandleFunc("/interest/update", s.handleInterestUpdate)
	mux.HandleFunc("/interest/delete", s.handleInterestDelete)
	mux.HandleFunc("/rsu", s.handleRSUVest)
	mux.HandleFunc("/sale", s.handleSale)
	mux.HandleFunc("/portfolio", s.handlePortfolio)
	mux.HandleFunc("/trade", s.handleTrade)
	mux.HandleFunc("/trade/update", s.handleTradeUpdate)
	mux.HandleFunc("/trade/delete", s.handleTradeDelete)
	mux.HandleFunc("/anniversaries.ics", s.handleAnniversariesICS)
	mux.HandleFunc("/portfolio/trend.json", s.handlePortfolioTrend)
	mux.HandleFunc("/portfolio/ticker", s.handlePortfolioTicker)
	mux.HandleFunc("/portfolio/merge", s.handlePortfolioMerge)
	mux.HandleFunc("/portfolio/unmerge", s.handlePortfolioUnmerge)
	mux.HandleFunc("/static/app.css", s.handleStaticCSS)
	mux.HandleFunc("/manifest.webmanifest", s.handleManifest)
	mux.HandleFunc("/sw.js", s.handleServiceWorker)
	mux.HandleFunc("/static/icon-192.png", pngHandler(icon192))
	mux.HandleFunc("/static/icon-512.png", pngHandler(icon512))
	mux.HandleFunc("/static/apple-touch-icon.png", pngHandler(iconApple))
	return mux
}

// handleStaticCSS serves the embedded stylesheet. It's a single file
// baked into the binary, so there's no directory to traverse and no
// disk read — just the bytes. pageShell links it with a ?v=<hash>
// that changes whenever the CSS does, so the response is safe to
// treat as immutable: a new build always requests a new URL.
func (s *Server) handleStaticCSS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("ETag", `"`+cssVersion+`"`)
	if match := r.Header.Get("If-None-Match"); match == `"`+cssVersion+`"` {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = io.WriteString(w, appCSS)
}

// pageShell wraps a rendered body in the shared document chrome: the
// <head> (stylesheet link, viewport) and the sticky top nav. title and
// body may contain template actions — pageShell only concatenates, the
// result is handed to template.Parse by the caller. active is the nav
// key to highlight ("dashboard", "portfolio", or "" for none).
func pageShell(title, active, body string) string {
	navLink := func(href, label, key string) string {
		class := "navlink"
		if key == active {
			class += " navlink-active"
		}
		return fmt.Sprintf(`<a class=%q href=%q>%s</a>`, class, href, label)
	}
	return `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>` + title + `</title>
<link rel="stylesheet" href="/static/app.css?v=` + cssVersion + `">
` + pwaHead + `<script>
// Shared Chart.js theming, pulled from the CSS custom properties so the
// charts follow the light/dark palette. Defined here; the dashboard and
// portfolio pages call themeCharts() once Chart.js itself has loaded.
const chartPalette = ["#3a66db", "#167c45", "#d98a2b", "#c23b32", "#7b61c9", "#2a9d9d", "#b5487e"];
const chartFill = "rgba(58, 102, 219, 0.14)";
function cssVar(name, fallback) {
	const v = getComputedStyle(document.documentElement).getPropertyValue(name).trim();
	return v || fallback;
}
function themeCharts() {
	if (typeof Chart === "undefined") return;
	Chart.defaults.font.family = cssVar("--font-sans", "sans-serif");
	Chart.defaults.font.size = 12;
	Chart.defaults.color = cssVar("--text-muted", "#666");
	Chart.defaults.borderColor = cssVar("--border", "#ddd");
}
function chartOptions(opts) {
	opts = opts || {};
	// Privacy mode (nav "Blur €" toggle): keep the chart shape but drop
	// the parts that spell out amounts — the value-axis tick labels and
	// the hover tooltips. Read at build time; the toggle reloads the
	// page, so charts are always constructed in the right mode.
	const priv = document.documentElement.classList.contains("privacy-mode");
	const o = {
		responsive: true,
		maintainAspectRatio: false,
		plugins: {
			legend: opts.legend === false ? {display: false} : {position: "bottom", labels: {boxWidth: 12, boxHeight: 12}},
			tooltip: {enabled: !priv},
		},
	};
	// Pie/doughnut charts have no axes — passing a scales config makes
	// Chart.js draw a stray grid behind them.
	if (opts.scales !== false) {
		o.scales = {
			x: {grid: {display: false}, ticks: {maxRotation: 0, autoSkip: true}},
			y: {grid: {color: cssVar("--border", "#e3e6eb")}, beginAtZero: true, ticks: {display: !priv}},
		};
	}
	return o;
}

// Privacy mode: the nav's toggle adds .privacy-mode to <html>. CSS
// blurs every .money figure while it's set; chartOptions() drops the
// value axis and tooltips from the charts. The choice is kept in
// localStorage and the class is applied here, before the body paints,
// so a reload never flashes the real numbers. Toggling reloads the
// page so the charts rebuild in the new mode from one code path.
(function () {
	var KEY = "taxman.privacy";
	var on = false;
	try { on = localStorage.getItem(KEY) === "1"; } catch (e) {}
	if (on) document.documentElement.classList.add("privacy-mode");
	document.addEventListener("DOMContentLoaded", function () {
		var btn = document.getElementById("privacy-toggle");
		if (!btn) return;
		btn.setAttribute("aria-pressed", on ? "true" : "false");
		btn.addEventListener("click", function () {
			on = !on;
			document.documentElement.classList.toggle("privacy-mode", on);
			try { localStorage.setItem(KEY, on ? "1" : "0"); } catch (e) {}
			location.reload();
		});
	});
})();
</script>
</head>
<body>
<header class="topnav">
<div class="topnav-inner">
<span class="brand">taxman</span>
<nav class="nav">` + navLink("/", "Dashboard", "dashboard") + navLink("/portfolio", "Portfolio", "portfolio") + `</nav>
<button type="button" id="privacy-toggle" class="navbtn" aria-pressed="false" title="Blur money figures for viewing in public">Blur &euro;</button>
</div>
</header>
<main class="container">
` + body + `
</main>
</body>
</html>
`
}

// holdingRow is one row of the dashboard's holdings table, including
// its P&L when one was computable.
type holdingRow struct {
	Instrument     string
	Description    string // human-readable name, when the source export provided one — see ledger.Transaction.Description
	Classification classify.Classification
	Unclassified   bool

	// Kind is "cgt" or "exit_tax" when this holding's classification
	// has a P&L computation; empty otherwise (unclassified holdings,
	// or a classification with no engine support).
	Kind string

	// RealisedGain is this holding's net realised gain/loss for the
	// scope in view (the selected year, or all years). TaxableGain and
	// TaxDue are populated for exit-tax holdings only — CGT's exemption
	// and loss relief are personal and reported once at the year level
	// (dashboardSummary.CGT*), never per holding.
	RealisedGain string
	TaxableGain  string
	TaxDue       string

	// RefundDue and DeemedCharges describe the 8-year deemed-disposal
	// side of an exit-tax holding: how many anniversaries were charged
	// in the scope in view, and how much tax paid on an earlier
	// anniversary has since become repayable.
	RefundDue     string
	DeemedCharges int

	ComputeError string // set instead of the above when computation failed for this holding alone
}

// dashboardSummary is the dashboard's running-liability-by-tax-type
// section: SPEC.md §7's "merged P&L, running liability by tax type",
// computed live across every holding currently in the ledger. It is
// NOT persisted as audit.Records — see the note on handleDashboard —
// so it intentionally does not claim to link to an audit trail the
// way a `taxman report` figure would.
type dashboardSummary struct {
	CGTTaxDue     string
	CGTError      string // set when CGT could not be aggregated (a holding failed to FIFO-match)
	ExitTaxTaxDue string
	// ExitTaxRefundDue is deemed-disposal tax already paid that has
	// since become repayable, shown separately because it is a separate
	// line on a return — it is not netted off ExitTaxTaxDue.
	ExitTaxRefundDue string
	DIRTInterest     string
	DIRTTaxDue       string
	DIRTError        string

	// CGTDetail is populated only when a single tax year is selected —
	// the year-level breakdown from engine.CGTYearResult. CGTAllYears
	// marks the all-years view, where CGTTaxDue is the sum of each
	// year's own charge (each year has its own €1,270 exemption and
	// loss carry-forward) and no single-year breakdown applies.
	CGTDetail                 bool
	CGTAllYears               bool
	CGTNetChargeableGain      string
	CGTLossBroughtForwardUsed string
	CGTLossCarriedForward     string
	CGTAnnualExemptionUsed    string
	CGTTaxableGain            string

	TotalLiability string
}

// handleDashboard computes and renders the running P&L/liability
// dashboard.
//
// The P&L shown here is computed fresh on every request directly from
// the ledger via internal/engine — it is deliberately NOT written to
// internal/audit's Records table, unlike the figures `taxman report`
// is meant to produce (see cmd/taxman/report.go's own note that it
// doesn't yet persist audit records either). Persisting on every GET
// would append a duplicate Record set on every page load, since
// audit.Store.Insert has no dedup; wiring live dashboard figures to
// the audit trail properly is left for when report's own persistence
// gap is closed, so both go through the same path.
func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}

	// ?year=YYYY scopes every figure on the page to that calendar
	// (Irish tax) year. A bare "/" with no year key defaults to the
	// current tax year — the one you're most likely filing for. The
	// selector's "All years" option submits ?year= (the key present
	// but empty); that, and only that, gives the whole-history view.
	// An unparseable or out-of-range year is a 400 rather than a
	// silent fallback.
	selectedYear := time.Now().Year()
	if q := r.URL.Query(); q.Has("year") {
		raw := strings.TrimSpace(q.Get("year"))
		if raw == "" {
			selectedYear = 0 // "All years"
		} else {
			y, err := strconv.Atoi(raw)
			if err != nil || y < 1900 || y > 3000 {
				http.Error(w, fmt.Sprintf("invalid year %q", raw), http.StatusBadRequest)
				return
			}
			selectedYear = y
		}
	}

	txs, err := s.ledgerStore.All()
	if err != nil {
		http.Error(w, fmt.Sprintf("loading transactions: %v", err), http.StatusInternalServerError)
		return
	}

	// The holdings table and every per-holding P&L below it are about
	// lot-matched positions. Interest credits aren't a holding — they
	// have their own "Interest credits logged" card and feed the DIRT
	// line in the summary — so they're kept out of this view entirely
	// (otherwise every savings account collapses into a perpetually
	// UNCLASSIFIED holding row that can never be classified
	// meaningfully).
	var holdingTxs []ledger.Transaction
	for _, tx := range txs {
		if tx.Type != ledger.TypeInterest {
			holdingTxs = append(holdingTxs, tx)
		}
	}

	byInstrument := map[string][]ledger.Transaction{}
	for _, tx := range holdingTxs {
		byInstrument[tx.Instrument] = append(byInstrument[tx.Instrument], tx)
	}
	instruments := distinctInstruments(holdingTxs)

	// Fund holdings are computed across both chargeable events — actual
	// disposals and 8-year deemed disposals (engine.ComputeFundTax).
	// With no year selected the clock runs to today: an anniversary
	// that has passed is a charge that has arisen, whether or not a
	// return has been filed for it yet.
	computeFundTax := func(instrument string, holdingTxs []ledger.Transaction) (*engine.FundTaxResult, error) {
		if selectedYear == 0 {
			return engine.ComputeFundTax(instrument, holdingTxs, s.valuesStore, time.Now().UTC())
		}
		return engine.ComputeFundTaxForYear(instrument, holdingTxs, s.valuesStore, selectedYear)
	}

	summary := dashboardSummary{}
	exitTaxDue := decimal.Zero
	exitTaxRefund := decimal.Zero
	var disposals []engine.Disposal

	// CGT is aggregated at the tax-year level (one €1,270 exemption,
	// gains/losses netted across every holding, losses carried
	// forward), so each CGT_ASSET holding is only FIFO-matched here;
	// engine.AggregateCGTYear does the charge after the loop.
	cgtDisposalsByHolding := map[string][]engine.Disposal{}
	cgtRowIndex := map[string]int{}
	cgtMatchBlocked := false

	rows := make([]holdingRow, 0, len(instruments))
	for _, instrument := range instruments {
		classification, err := s.classifyStore.Classify(instrument)
		if err != nil {
			http.Error(w, fmt.Sprintf("classifying %s: %v", instrument, err), http.StatusInternalServerError)
			return
		}
		row := holdingRow{
			Instrument:     instrument,
			Description:    holdingDescription(byInstrument[instrument]),
			Classification: classification,
			Unclassified:   classification == classify.Unclassified,
		}

		// A compute error (e.g. an unresolvable FX rate) blocks only
		// this holding, the same way an UNCLASSIFIED holding blocks only
		// itself: it's shown, not hidden, and the rest of the dashboard
		// still renders.
		switch classification {
		case classify.CGTAsset:
			row.Kind = "cgt"
			holdingDisposals, err := engine.CGTDisposals(byInstrument[instrument])
			if err != nil {
				row.ComputeError = err.Error()
				cgtMatchBlocked = true
			} else {
				cgtDisposalsByHolding[instrument] = holdingDisposals
				cgtRowIndex[instrument] = len(rows)
			}

		case classify.ExitTaxFund:
			row.Kind = "exit_tax"
			result, err := computeFundTax(instrument, byInstrument[instrument])
			if err != nil {
				row.ComputeError = err.Error()
			} else {
				row.RealisedGain = result.TotalGain.String()
				row.TaxableGain = result.TaxableGain.String()
				row.TaxDue = result.TaxDue.String()
				row.DeemedCharges = len(result.DeemedDisposals)
				if result.RefundDue.IsPositive() {
					row.RefundDue = result.RefundDue.String()
				}
				exitTaxDue = exitTaxDue.Add(result.TaxDue)
				exitTaxRefund = exitTaxRefund.Add(result.RefundDue)
				for _, d := range result.Disposals {
					disposals = append(disposals, d.Disposal)
				}
			}
		}

		rows = append(rows, row)
	}

	cgtTaxDue := decimal.Zero
	switch {
	case cgtMatchBlocked:
		summary.CGTError = "one or more CGT holdings could not be matched (see the holdings table); the CGT charge is not shown"
	case len(cgtDisposalsByHolding) == 0:
		// no CGT holdings; nothing to do
	case selectedYear != 0:
		cy, err := engine.AggregateCGTYear(cgtDisposalsByHolding, selectedYear)
		if err != nil {
			summary.CGTError = err.Error()
		} else {
			cgtTaxDue = cy.TaxDue
			summary.CGTDetail = true
			summary.CGTNetChargeableGain = cy.NetChargeableGain.String()
			summary.CGTLossBroughtForwardUsed = cy.LossBroughtForwardUsed.String()
			summary.CGTLossCarriedForward = cy.LossCarriedForward.String()
			summary.CGTAnnualExemptionUsed = cy.AnnualExemptionUsed.String()
			summary.CGTTaxableGain = cy.TaxableGain.String()
			for _, h := range cy.Holdings {
				if idx, ok := cgtRowIndex[h.Instrument]; ok {
					rows[idx].RealisedGain = h.RealisedGain.String()
				}
				disposals = append(disposals, h.Disposals...)
			}
		}
	default:
		// All-years view: the CGT charge is the sum of every disposal
		// year's own charge — each year gets its own exemption and the
		// deterministic loss-carry-forward chain. Per-holding realised
		// gain is the whole-history figure.
		total, err := allYearsCGTTaxDue(cgtDisposalsByHolding)
		if err != nil {
			summary.CGTError = err.Error()
		} else {
			cgtTaxDue = total
			summary.CGTAllYears = true
			for instrument, holdingDisposals := range cgtDisposalsByHolding {
				if idx, ok := cgtRowIndex[instrument]; ok {
					rows[idx].RealisedGain = sumDisposalGains(holdingDisposals).String()
				}
				disposals = append(disposals, holdingDisposals...)
			}
		}
	}

	if summary.CGTError == "" {
		summary.CGTTaxDue = cgtTaxDue.String()
	}
	summary.ExitTaxTaxDue = exitTaxDue.String()
	if exitTaxRefund.IsPositive() {
		summary.ExitTaxRefundDue = exitTaxRefund.String()
	}

	// DIRT is computed once across every interest credit (optionally
	// year-scoped), not per holding — interest isn't tied to a
	// lot-matched holding the way CGT/exit-tax disposals are (see
	// internal/engine/dirt.go).
	var interestTxs []ledger.Transaction
	for _, tx := range txs {
		if tx.Type == ledger.TypeInterest {
			interestTxs = append(interestTxs, tx)
		}
	}
	dirtTaxDue := decimal.Zero
	if len(interestTxs) > 0 {
		var result *engine.DIRTResult
		var derr error
		if selectedYear == 0 {
			result, derr = engine.ComputeDIRT(interestTxs)
		} else {
			result, derr = engine.ComputeDIRTForYear(interestTxs, selectedYear)
		}
		if derr != nil {
			summary.DIRTError = derr.Error()
		} else {
			dirtTaxDue = result.TaxDue
			summary.DIRTInterest = result.TotalInterest.String()
			summary.DIRTTaxDue = result.TaxDue.String()
		}
	}

	summary.TotalLiability = cgtTaxDue.Add(exitTaxDue).Add(dirtTaxDue).String()

	// The individual interest credits behind the DIRT figure, each with
	// its row id so the dashboard can offer an edit/delete control for a
	// mistyped date or amount. Not year-scoped — a mistake is worth
	// seeing whichever year is in view.
	stored, err := s.ledgerStore.ManualInterestCredits()
	if err != nil {
		http.Error(w, fmt.Sprintf("loading interest credits: %v", err), http.StatusInternalServerError)
		return
	}
	interestCredits := make([]interestCreditRow, 0, len(stored))
	for _, ic := range stored {
		interestCredits = append(interestCredits, interestCreditRow{
			ID:     ic.ID,
			Source: ic.Instrument,
			Date:   ic.Date.Format("2006-01-02"),
			Amount: ic.Price.String(),
		})
	}

	// Names already used, offered as suggestions on the entry form so a
	// second credit for the same account needn't be retyped exactly.
	interestSources, err := s.ledgerStore.ManualInterestSources()
	if err != nil {
		http.Error(w, fmt.Sprintf("loading interest sources: %v", err), http.StatusInternalServerError)
		return
	}

	storedTrades, err := s.ledgerStore.ManualTrades()
	if err != nil {
		http.Error(w, fmt.Sprintf("loading manual trades: %v", err), http.StatusInternalServerError)
		return
	}
	manualTrades := make([]manualTradeRow, 0, len(storedTrades))
	for _, t := range storedTrades {
		manualTrades = append(manualTrades, manualTradeRow{
			ID:         t.ID,
			Kind:       string(t.Type),
			Instrument: t.Instrument,
			Date:       t.Date.Format("2006-01-02"),
			Quantity:   t.Quantity.String(),
			Price:      t.Price.String(),
			Currency:   t.Currency,
		})
	}

	chartJS, err := chartDataJS(summary, disposals)
	if err != nil {
		http.Error(w, fmt.Sprintf("building chart data: %v", err), http.StatusInternalServerError)
		return
	}

	// The selector only lists years that have transactions; make sure
	// whatever year is actually in view is offered too (the current-year
	// default, or a hand-typed ?year=, may not have any transactions yet)
	// so it can render as the selected option.
	years := distinctYears(txs)
	if selectedYear != 0 && !slices.Contains(years, selectedYear) {
		years = append(years, selectedYear)
		sort.Sort(sort.Reverse(sort.IntSlice(years)))
	}

	// The schedule is built at the same point in time the liability
	// above was computed at, so "due" means the same thing in both
	// halves of the page: with a year selected, 31 December of that
	// year (mirroring engine.ComputeFundTaxForYear); with "all years",
	// today.
	scheduleAsOf := time.Now().UTC()
	if selectedYear != 0 {
		scheduleAsOf = time.Date(selectedYear, 12, 31, 0, 0, 0, 0, time.UTC)
	}

	anniversaries, needValues, err := s.anniversarySchedule(instruments, byInstrument, scheduleAsOf)
	if err != nil {
		http.Error(w, fmt.Sprintf("building the deemed-disposal schedule: %v", err), http.StatusInternalServerError)
		return
	}

	if err := dashboardTemplate.Execute(w, dashboardData{
		Holdings:          rows,
		Anniversaries:     anniversaries,
		NeedValues:        needValues,
		Platforms:         ingest.Platforms,
		Summary:           summary,
		InterestCredits:   interestCredits,
		InterestSources:   interestSources,
		InterestBatchRows: make([]struct{}, interestBatchRows),
		ChartDataJS:       chartJS,
		TradeHoldings:     tradeHoldings(txs),
		TradeBatchRows:    make([]struct{}, tradeBatchRows),
		ManualTrades:      manualTrades,
		Years:             years,
		SelectedYear:      selectedYear,
	}); err != nil {
		http.Error(w, fmt.Sprintf("rendering dashboard: %v", err), http.StatusInternalServerError)
	}
}

// chartPnLPoint is one point on the P&L-over-time chart: the
// cumulative realized gain as of Date, across every disposal up to
// and including that date.
type chartPnLPoint struct {
	Date           string `json:"date"`
	CumulativeGain string `json:"cumulativeGain"`
}

// chartDashboardData is the JSON shape the dashboard's inline JS
// reads to draw both charts (SPEC.md §7). Tax-due fields default to
// "0" rather than an empty string when a dashboardSummary field
// wasn't set (e.g. no interest transactions yet), so the chart never
// has to handle a blank/NaN value.
type chartDashboardData struct {
	CGTTaxDue     string          `json:"cgtTaxDue"`
	ExitTaxTaxDue string          `json:"exitTaxTaxDue"`
	DIRTTaxDue    string          `json:"dirtTaxDue"`
	PnLSeries     []chartPnLPoint `json:"pnlSeries"`
}

// chartDataJS marshals the dashboard's chart data to JSON and wraps
// it as template.JS so html/template embeds it verbatim as a
// JavaScript object literal (see dashboardTemplate's `const
// dashboardData = {{.ChartDataJS}};`) rather than HTML-escaping it.
//
// disposals is the flat set of every CGT/exit-tax Disposal across all
// holdings that computed successfully this request (a holding left
// UNCLASSIFIED, or one whose computation errored, contributes
// nothing — same exclusion the rest of the dashboard already applies
// per-holding). It's sorted by date and turned into a cumulative-gain
// series; interest (DIRT) isn't a disposal and isn't included here.
func chartDataJS(summary dashboardSummary, disposals []engine.Disposal) (template.JS, error) {
	sort.Slice(disposals, func(i, j int) bool { return disposals[i].Date.Before(disposals[j].Date) })

	series := make([]chartPnLPoint, 0, len(disposals))
	cumulative := decimal.Zero
	for _, d := range disposals {
		cumulative = cumulative.Add(d.Gain)
		series = append(series, chartPnLPoint{
			Date:           d.Date.Format("2006-01-02"),
			CumulativeGain: cumulative.String(),
		})
	}

	data := chartDashboardData{
		CGTTaxDue:     orZero(summary.CGTTaxDue),
		ExitTaxTaxDue: orZero(summary.ExitTaxTaxDue),
		DIRTTaxDue:    orZero(summary.DIRTTaxDue),
		PnLSeries:     series,
	}
	b, err := json.Marshal(data)
	if err != nil {
		return "", fmt.Errorf("marshaling chart data: %w", err)
	}
	return template.JS(b), nil
}

// orZero returns "0" in place of an empty string, for numeric
// dashboardSummary fields that are left unset when there's nothing to
// compute (e.g. DIRTTaxDue with no interest transactions).
func orZero(s string) string {
	if s == "" {
		return "0"
	}
	return s
}

// sumDisposalGains totals a holding's disposal gains/losses (whole
// history), for the all-years dashboard view's per-holding realised
// gain column.
func sumDisposalGains(ds []engine.Disposal) decimal.Decimal {
	total := decimal.Zero
	for _, d := range ds {
		total = total.Add(d.Gain)
	}
	return total
}

// allYearsCGTTaxDue is the all-years CGT charge: the sum of each
// disposal year's own aggregate charge. Each year is assessed with its
// own €1,270 exemption and the same deterministic loss-carry-forward
// replay engine.AggregateCGTYear performs, so summing the years is
// internally consistent — it is not the same as taxing every year's
// gains in one lump with a single exemption.
func allYearsCGTTaxDue(disposalsByHolding map[string][]engine.Disposal) (decimal.Decimal, error) {
	years := map[int]bool{}
	for _, ds := range disposalsByHolding {
		for _, d := range ds {
			years[d.Date.Year()] = true
		}
	}
	ordered := make([]int, 0, len(years))
	for y := range years {
		ordered = append(ordered, y)
	}
	sort.Ints(ordered)

	total := decimal.Zero
	for _, y := range ordered {
		cy, err := engine.AggregateCGTYear(disposalsByHolding, y)
		if err != nil {
			return decimal.Zero, err
		}
		total = total.Add(cy.TaxDue)
	}
	return total, nil
}

func (s *Server) handleAuditDetail(w http.ResponseWriter, r *http.Request) {
	instrument := strings.TrimPrefix(r.URL.Path, "/audit/")
	if instrument == "" {
		http.NotFound(w, r)
		return
	}

	records, err := s.auditStore.ForInstrument(instrument)
	if err != nil {
		http.Error(w, fmt.Sprintf("loading audit records for %s: %v", instrument, err), http.StatusInternalServerError)
		return
	}

	if err := auditDetailTemplate.Execute(w, auditDetailData{Instrument: instrument, Records: records}); err != nil {
		http.Error(w, fmt.Sprintf("rendering audit detail: %v", err), http.StatusInternalServerError)
	}
}

// handleImport implements the web equivalent of `taxman import`:
// POST /import with a multipart "file" field and an optional
// "platform" field (empty/omitted means auto-detect from the file's
// header, same as the CLI). On success it redirects back to the
// dashboard; on any failure — no file, an unparseable file, a header
// no detector recognizes — it responds 400 with the error message
// rather than silently dropping or guessing at the upload.
func (s *Server) handleImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if err := r.ParseMultipartForm(maxUploadSize); err != nil {
		http.Error(w, fmt.Sprintf("parsing upload: %v", err), http.StatusBadRequest)
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		http.Error(w, fmt.Sprintf("reading uploaded file: %v", err), http.StatusBadRequest)
		return
	}
	defer func() { _ = file.Close() }()

	platform := r.FormValue("platform")

	resolvedPlatform, txs, warnings, err := ingest.ParseReader(file, header.Filename, platform)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Warn (never block) when a parsed trade matches one already entered
	// by hand, which the fingerprint cannot dedupe (SPEC.md §18).
	if nearMatches, err := ingest.NearMatchWarnings(s.conn, txs); err != nil {
		warnings = append(warnings, fmt.Sprintf("could not check for trades entered by hand: %v", err))
	} else {
		warnings = append(warnings, nearMatches...)
	}

	inserted, skipped, err := ingest.Store(s.conn, txs)
	if err != nil {
		http.Error(w, fmt.Sprintf("storing transactions from %s (platform: %s): %v", header.Filename, resolvedPlatform, err), http.StatusInternalServerError)
		return
	}

	// A clean import (no warnings) goes straight back to the
	// dashboard. A file with skipped rows worth knowing about (e.g.
	// corporate actions — see internal/ingest/degiro/account.go) gets
	// a summary page instead of a silent redirect, so those don't go
	// unnoticed.
	if len(warnings) == 0 {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	if err := importResultTemplate.Execute(w, importResultData{
		Filename: header.Filename,
		Platform: resolvedPlatform,
		Inserted: inserted,
		Skipped:  skipped,
		Warnings: warnings,
	}); err != nil {
		http.Error(w, fmt.Sprintf("rendering import result: %v", err), http.StatusInternalServerError)
	}
}

// handleClassify implements the web equivalent of `taxman classify
// --set`: POST /classify with "instrument" and "classification"
// ("CGT_ASSET" or "EXIT_TAX_FUND" — Unclassified is deliberately not
// settable here either, same as the CLI: it's the absence of an
// override, not a choice). On success it redirects back to the
// dashboard; a missing instrument or an unrecognized classification
// value returns 400 without writing anything, rather than guessing.
func (s *Server) handleClassify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, fmt.Sprintf("parsing form: %v", err), http.StatusBadRequest)
		return
	}

	instrument := r.FormValue("instrument")
	if instrument == "" {
		http.Error(w, "classify: instrument is required", http.StatusBadRequest)
		return
	}

	classificationArg := r.FormValue("classification")
	classification, ok := classify.ValidClassifications[classificationArg]
	if !ok {
		http.Error(w, fmt.Sprintf("classify: invalid classification %q (expected CGT_ASSET or EXIT_TAX_FUND)", classificationArg), http.StatusBadRequest)
		return
	}

	if err := s.classifyStore.Set(instrument, classification); err != nil {
		http.Error(w, fmt.Sprintf("classify: setting %s: %v", instrument, err), http.StatusInternalServerError)
		return
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// handleInterest logs one or more hand-entered interest credits for a
// single account: POST /interest with one "source" (the user's own
// name for the account — free text, required) and parallel "date"
// (YYYY-MM-DD) / "amount" (positive decimal) fields, one pair per row
// of the dashboard's batch grid. Rows left entirely blank are skipped;
// a row with only one of the pair filled is a 400 naming the row, and
// nothing is written — the batch is all-or-nothing on validation.
// Savings accounts have no clean CSV export, so this is the only way
// interest enters the ledger; currency is fixed to EUR, which is what
// DIRT is computed in. On success it redirects back to the dashboard.
// A single filled row is just a batch of one, so this stays the
// single-entry path too.
func (s *Server) handleInterest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, fmt.Sprintf("parsing form: %v", err), http.StatusBadRequest)
		return
	}

	source := r.FormValue("source")

	dates, amounts := r.Form["date"], r.Form["amount"]
	if len(dates) != len(amounts) {
		http.Error(w, "interest: mismatched date and amount fields", http.StatusBadRequest)
		return
	}
	var credits []ledger.Transaction
	for i := range dates {
		date, amount := strings.TrimSpace(dates[i]), strings.TrimSpace(amounts[i])
		if date == "" && amount == "" {
			continue // untouched grid row
		}
		tx, err := interest.NewCredit(source, date, amount)
		if err != nil {
			http.Error(w, fmt.Sprintf("interest: row %d: %v", i+1, err), http.StatusBadRequest)
			return
		}
		credits = append(credits, tx)
	}
	if len(credits) == 0 {
		http.Error(w, "interest: no interest payments to log", http.StatusBadRequest)
		return
	}

	for _, tx := range credits {
		if _, err := s.ledgerStore.Insert(tx); err != nil {
			http.Error(w, fmt.Sprintf("interest: inserting: %v", err), http.StatusInternalServerError)
			return
		}
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// handleInterestUpdate corrects a hand-entered interest credit: POST
// /interest/update with an `id` (the row shown on the dashboard) and
// the same `source`, `date` and `amount` fields handleInterest takes.
// All three are editable — a mistyped account name is as correctable
// as a mistyped amount — and the fingerprint is recomputed over the
// corrected values. An id that isn't a manual interest credit is a
// 404; a correction that would duplicate another credit is a 409; a
// validation failure is a 400.
func (s *Server) handleInterestUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, fmt.Sprintf("parsing form: %v", err), http.StatusBadRequest)
		return
	}

	id, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("id")), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, fmt.Sprintf("interest: invalid id %q", r.FormValue("id")), http.StatusBadRequest)
		return
	}

	tx, err := interest.NewCredit(r.FormValue("source"), r.FormValue("date"), r.FormValue("amount"))
	if err != nil {
		http.Error(w, fmt.Sprintf("interest: %v", err), http.StatusBadRequest)
		return
	}

	switch err := s.ledgerStore.UpdateManualInterestCredit(id, tx); {
	case errors.Is(err, ledger.ErrNotManualInterest):
		http.Error(w, "interest: no such interest credit", http.StatusNotFound)
		return
	case errors.Is(err, ledger.ErrDuplicateInterestCredit):
		http.Error(w, "interest: an interest credit with that date and amount already exists", http.StatusConflict)
		return
	case err != nil:
		http.Error(w, fmt.Sprintf("interest: updating: %v", err), http.StatusInternalServerError)
		return
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// handleInterestDelete removes a hand-entered interest credit: POST
// /interest/delete with an `id`. An id that isn't a manual interest
// credit is a 404. No `source` is needed — the delete keys on id
// alone, scoped to hand-entered credits.
func (s *Server) handleInterestDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, fmt.Sprintf("parsing form: %v", err), http.StatusBadRequest)
		return
	}

	id, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("id")), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, fmt.Sprintf("interest: invalid id %q", r.FormValue("id")), http.StatusBadRequest)
		return
	}

	switch err := s.ledgerStore.DeleteManualInterestCredit(id); {
	case errors.Is(err, ledger.ErrNotManualInterest):
		http.Error(w, "interest: no such interest credit", http.StatusNotFound)
		return
	case err != nil:
		http.Error(w, fmt.Sprintf("interest: deleting: %v", err), http.StatusInternalServerError)
		return
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// handleRSUVest logs a hand-entered RSU vesting event: POST /rsu with
// "symbol", "date" (YYYY-MM-DD), "quantity", "fmv" (vest-date fair
// market value per share) and an optional "currency" (defaults to USD)
// form field. It's for when the E*TRADE export on hand doesn't present
// vests as importable rows. The vest is the CGT acquisition event, so
// it's stored as an rsu_vest transaction — a FIFO lot whose cost basis
// is the FMV, restated to euro at the vest-date ECB rate by the engine
// (never here). On success it redirects to the dashboard, same as
// handleInterest; a missing/invalid field is a 400 that writes
// nothing.
func (s *Server) handleRSUVest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, fmt.Sprintf("parsing form: %v", err), http.StatusBadRequest)
		return
	}

	currency := strings.TrimSpace(r.FormValue("currency"))
	if currency == "" {
		currency = "USD" // the common case; E*TRADE RSUs are US-listed
	}
	tx, err := etrade.NewRSUVest(
		r.FormValue("symbol"),
		r.FormValue("date"),
		r.FormValue("quantity"),
		r.FormValue("fmv"),
		currency,
	)
	if err != nil {
		http.Error(w, fmt.Sprintf("rsu: %v", err), http.StatusBadRequest)
		return
	}

	if _, err := s.ledgerStore.Insert(tx); err != nil {
		http.Error(w, fmt.Sprintf("rsu: inserting: %v", err), http.StatusInternalServerError)
		return
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// handleSale logs a hand-entered stock sale: POST /sale with "symbol",
// "date" (YYYY-MM-DD), "quantity", "price" (sale price per share) and
// an optional "currency" (defaults to USD) form field. It's for when
// there's no clean E*TRADE export for a sale either — the disposal-side
// counterpart to handleRSUVest. It's stored as a sell transaction,
// which internal/engine's FIFO matcher consumes against the holding's
// open lots exactly as it would an imported sale, restated to euro at
// the sale-date ECB rate (never here). On success it redirects to the
// dashboard, same as handleRSUVest; a missing/invalid field is a 400
// that writes nothing.
func (s *Server) handleSale(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, fmt.Sprintf("parsing form: %v", err), http.StatusBadRequest)
		return
	}

	currency := strings.TrimSpace(r.FormValue("currency"))
	if currency == "" {
		currency = "USD" // the common case; E*TRADE holdings are US-listed
	}
	tx, err := etrade.NewSale(
		r.FormValue("symbol"),
		r.FormValue("date"),
		r.FormValue("quantity"),
		r.FormValue("price"),
		currency,
	)
	if err != nil {
		http.Error(w, fmt.Sprintf("sale: %v", err), http.StatusBadRequest)
		return
	}

	if _, err := s.ledgerStore.Insert(tx); err != nil {
		http.Error(w, fmt.Sprintf("sale: inserting: %v", err), http.StatusInternalServerError)
		return
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// manualTradeRow is one hand-entered buy or sell listed on the
// dashboard, with its row id so the edit and delete forms can target
// it. Instrument is shown but not editable.
type manualTradeRow struct {
	ID         int64
	Kind       string // "buy" or "sell"
	Instrument string
	Date       string // YYYY-MM-DD
	Quantity   string
	Price      string
	Currency   string
}

// resolveAlias returns tx with its Instrument alias-resolved, the form
// ledger.Store.All hands the engine and the oversell guard.
func resolveAlias(tx ledger.Transaction, aliasMap map[string]string) ledger.Transaction {
	if canonical, ok := aliasMap[tx.Instrument]; ok {
		tx.Instrument = canonical
	}
	return tx
}

// parseTradeID reads the "id" form field of /trade/update and
// /trade/delete.
func parseTradeID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("id")), 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid id %q", r.FormValue("id"))
	}
	return id, nil
}

// findManualTrade returns the hand-entered trade with the given row id,
// ok false when there is none (an imported row is never a match).
func (s *Server) findManualTrade(id int64) (trade ledger.StoredTrade, ok bool, err error) {
	trades, err := s.ledgerStore.ManualTrades()
	if err != nil {
		return ledger.StoredTrade{}, false, err
	}
	for _, t := range trades {
		if t.ID == id {
			return t, true, nil
		}
	}
	return ledger.StoredTrade{}, false, nil
}

// handleTradeUpdate corrects a hand-entered trade: POST /trade/update
// with an `id` and the `kind`, `date`, `quantity`, `price` and
// `currency` fields /trade takes. The instrument is fixed: to move a
// trade to another holding, delete it and log it again. The fingerprint
// is recomputed. An id that isn't a manual trade is a 404, a correction
// that duplicates another stored transaction a 409, and a validation
// failure or one that would leave any sell larger than the quantity
// held at its date a 400 that changes nothing. See SPEC.md §18.
func (s *Server) handleTradeUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, fmt.Sprintf("parsing form: %v", err), http.StatusBadRequest)
		return
	}
	id, err := parseTradeID(r)
	if err != nil {
		http.Error(w, "trade: "+err.Error(), http.StatusBadRequest)
		return
	}
	stored, found, err := s.findManualTrade(id)
	if err != nil {
		http.Error(w, fmt.Sprintf("trade: loading trades: %v", err), http.StatusInternalServerError)
		return
	}
	if !found {
		http.Error(w, "trade: no such manual trade", http.StatusNotFound)
		return
	}

	tx, err := manualtrade.NewTrade(r.FormValue("kind"), stored.Instrument,
		r.FormValue("date"), r.FormValue("quantity"), r.FormValue("price"), r.FormValue("currency"))
	if err != nil {
		http.Error(w, fmt.Sprintf("trade: %v", err), http.StatusBadRequest)
		return
	}

	existing, aliasMap, err := s.ledgerAndAliases()
	if err != nil {
		http.Error(w, fmt.Sprintf("trade: %v", err), http.StatusInternalServerError)
		return
	}
	without := manualtrade.Remove(existing, resolveAlias(stored.Transaction, aliasMap))
	if err := manualtrade.CheckNoOversell(without, []ledger.Transaction{resolveAlias(tx, aliasMap)}); err != nil {
		http.Error(w, fmt.Sprintf("trade: %v", err), http.StatusBadRequest)
		return
	}

	switch err := s.ledgerStore.UpdateManualTrade(id, tx); {
	case errors.Is(err, ledger.ErrNotManualTrade):
		http.Error(w, "trade: no such manual trade", http.StatusNotFound)
		return
	case errors.Is(err, ledger.ErrDuplicateManualTrade):
		http.Error(w, "trade: a trade with those values already exists", http.StatusConflict)
		return
	case err != nil:
		http.Error(w, fmt.Sprintf("trade: updating: %v", err), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// handleTradeDelete removes a hand-entered trade: POST /trade/delete
// with an `id`. An id that isn't a manual trade is a 404. Deleting a buy
// that a later sell depends on is a 400 that deletes nothing.
func (s *Server) handleTradeDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, fmt.Sprintf("parsing form: %v", err), http.StatusBadRequest)
		return
	}
	id, err := parseTradeID(r)
	if err != nil {
		http.Error(w, "trade: "+err.Error(), http.StatusBadRequest)
		return
	}
	stored, found, err := s.findManualTrade(id)
	if err != nil {
		http.Error(w, fmt.Sprintf("trade: loading trades: %v", err), http.StatusInternalServerError)
		return
	}
	if !found {
		http.Error(w, "trade: no such manual trade", http.StatusNotFound)
		return
	}

	existing, aliasMap, err := s.ledgerAndAliases()
	if err != nil {
		http.Error(w, fmt.Sprintf("trade: %v", err), http.StatusInternalServerError)
		return
	}
	target := resolveAlias(stored.Transaction, aliasMap)
	if err := manualtrade.CheckHoldings(manualtrade.Remove(existing, target), target.Instrument); err != nil {
		http.Error(w, fmt.Sprintf("trade: deleting this would break a later sale: %v", err), http.StatusBadRequest)
		return
	}

	switch err := s.ledgerStore.DeleteManualTrade(id); {
	case errors.Is(err, ledger.ErrNotManualTrade):
		http.Error(w, "trade: no such manual trade", http.StatusNotFound)
		return
	case err != nil:
		http.Error(w, fmt.Sprintf("trade: deleting: %v", err), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// ledgerAndAliases loads every transaction (alias-resolved) and the
// alias map, the two inputs the oversell guard needs.
func (s *Server) ledgerAndAliases() ([]ledger.Transaction, map[string]string, error) {
	existing, err := s.ledgerStore.All()
	if err != nil {
		return nil, nil, fmt.Errorf("loading ledger: %w", err)
	}
	aliasMap, err := s.aliasStore.All()
	if err != nil {
		return nil, nil, fmt.Errorf("loading aliases: %w", err)
	}
	return existing, aliasMap, nil
}

// portfolioPosition is one currently-held instrument on the portfolio
// tradeHolding is one option in the "Log trade" card's holding picker:
// an instrument that already has buys, sells or vests in the ledger.
type tradeHolding struct {
	Key   string
	Label string
}

// tradeHoldings lists the instruments a manual trade may be logged
// against: those with at least one buy, sell or RSU vest. A savings
// account that only has interest credits is not a holding. txs come
// from ledger.Store.All, so keys are alias-resolved (SPEC.md §17).
func tradeHoldings(txs []ledger.Transaction) []tradeHolding {
	labels := map[string]string{}
	for _, tx := range txs {
		switch tx.Type {
		case ledger.TypeBuy, ledger.TypeSell, ledger.TypeRSUVest:
			if tx.Description != "" || labels[tx.Instrument] == "" {
				labels[tx.Instrument] = tx.Description
			}
		}
	}
	out := make([]tradeHolding, 0, len(labels))
	for key, desc := range labels {
		label := key
		if desc != "" {
			label = desc + " (" + key + ")"
		}
		out = append(out, tradeHolding{Key: key, Label: label})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// tradeBatchRows is how many blank rows the "Log trade" grid starts
// with; the "Add row" button clones more. One row is the common case.
const tradeBatchRows = 1

// formAt returns the i-th value of a repeated form field, trimmed, or
// "" when the field has fewer values (a client that omits a column).
func formAt(values []string, i int) string {
	if i < len(values) {
		return strings.TrimSpace(values[i])
	}
	return ""
}

// handleTrade logs hand-entered stock or ETF buys and sells: POST /trade
// with parallel "kind" (buy|sell), "instrument" (a holding picked from
// the list), "new_instrument" (an ISIN or ticker typed in), "classification",
// "date" (YYYY-MM-DD), "quantity", "price" (per unit, in "currency") and
// "currency" fields, one value per grid row, like /interest.
//
// Each trade is stored on ledger.PlatformManual and consumed by
// internal/engine's FIFO matcher exactly as an imported one would be,
// restated to euro at the trade-date rate (never here). Currency is
// required and never defaulted.
//
// An instrument that is not yet a holding must be typed in with an
// explicit CGT_ASSET or EXIT_TAX_FUND classification, recorded with the
// trade and never guessed; a known holding must not carry one (it would
// overwrite the user's earlier choice). For a new instrument any one of
// its rows in the batch may carry the classification, in any order, but
// those that do must agree. A sell larger than
// the quantity held at its date, counting the whole batch in date order,
// is refused: the engine treats that as a hard error that would break
// computation for the whole dashboard.
//
// The batch is all-or-nothing on validation: blank rows are skipped, but
// one invalid row, or no filled row at all, is a 400 that writes nothing.
// Valid trades are then inserted row by row. See SPEC.md §18.
func (s *Server) handleTrade(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, fmt.Sprintf("parsing form: %v", err), http.StatusBadRequest)
		return
	}

	existing, err := s.ledgerStore.All()
	if err != nil {
		http.Error(w, fmt.Sprintf("trade: loading ledger: %v", err), http.StatusInternalServerError)
		return
	}
	known := map[string]bool{}
	for _, h := range tradeHoldings(existing) {
		known[h.Key] = true
	}
	aliasMap, err := s.aliasStore.All()
	if err != nil {
		http.Error(w, fmt.Sprintf("trade: loading aliases: %v", err), http.StatusInternalServerError)
		return
	}

	f := r.PostForm
	rows := 0
	for _, name := range []string{"kind", "instrument", "new_instrument", "classification", "date", "quantity", "price", "currency"} {
		rows = max(rows, len(f[name]))
	}

	var trades []ledger.Transaction
	introduced := map[string]classify.Classification{} // classification given for each new instrument
	newInstrumentRow := map[string]int{}               // first row that mentions each new instrument
	for i := 0; i < rows; i++ {
		// A new instrument is typed into new_instrument and wins over
		// the picker, which only lists holdings already in the ledger.
		instrument := formAt(f["new_instrument"], i)
		if instrument == "" {
			instrument = formAt(f["instrument"], i)
		}
		date, quantity, price, currency := formAt(f["date"], i), formAt(f["quantity"], i), formAt(f["price"], i), formAt(f["currency"], i)
		if instrument == "" && date == "" && quantity == "" && price == "" && currency == "" {
			continue // untouched grid row (kind and classification have defaults)
		}

		tx, err := manualtrade.NewTrade(formAt(f["kind"], i), instrument, date, quantity, price, currency)
		if err != nil {
			http.Error(w, fmt.Sprintf("trade: row %d: %v", i+1, err), http.StatusBadRequest)
			return
		}

		// The classification is the user's statement about a holding's
		// tax treatment and is never guessed.
		classificationArg := formAt(f["classification"], i)
		if known[tx.Instrument] {
			if classificationArg != "" {
				http.Error(w, fmt.Sprintf("trade: row %d: %q is already a holding; leave classification blank (change it on the classification form)", i+1, tx.Instrument), http.StatusBadRequest)
				return
			}
		} else {
			if canonical, isAlias := aliasMap[tx.Instrument]; isAlias {
				http.Error(w, fmt.Sprintf("trade: row %d: %q is merged into %q; log the trade against %q", i+1, tx.Instrument, canonical, canonical), http.StatusBadRequest)
				return
			}
			if _, seen := newInstrumentRow[tx.Instrument]; !seen {
				newInstrumentRow[tx.Instrument] = i + 1
			}
			// Any row of a new instrument may carry its classification
			// (so row order doesn't matter), but all that do must agree.
			if classificationArg != "" {
				c, ok := classify.ValidClassifications[classificationArg]
				if !ok {
					http.Error(w, fmt.Sprintf("trade: row %d: invalid classification %q (expected CGT_ASSET or EXIT_TAX_FUND)", i+1, classificationArg), http.StatusBadRequest)
					return
				}
				if prior, set := introduced[tx.Instrument]; set && prior != c {
					http.Error(w, fmt.Sprintf("trade: row %d: %q is given classification %s here but %s in another row", i+1, tx.Instrument, c, prior), http.StatusBadRequest)
					return
				}
				introduced[tx.Instrument] = c
			}
		}

		trades = append(trades, tx)
	}
	if len(trades) == 0 {
		http.Error(w, "trade: no trades to log", http.StatusBadRequest)
		return
	}
	for instrument, row := range newInstrumentRow {
		if _, ok := introduced[instrument]; !ok {
			http.Error(w, fmt.Sprintf("trade: row %d: %q is not a holding in the ledger yet; choose its classification (CGT_ASSET or EXIT_TAX_FUND)", row, instrument), http.StatusBadRequest)
			return
		}
	}

	if err := manualtrade.CheckNoOversell(existing, trades); err != nil {
		http.Error(w, fmt.Sprintf("trade: %v", err), http.StatusBadRequest)
		return
	}

	// Classifications first: a leftover entry for an instrument with no
	// transactions is inert, whereas a trade with no classification
	// would block that holding's computation.
	for instrument, c := range introduced {
		if err := s.classifyStore.Set(instrument, c); err != nil {
			http.Error(w, fmt.Sprintf("trade: classifying %s: %v", instrument, err), http.StatusInternalServerError)
			return
		}
	}

	for _, tx := range trades {
		if _, err := s.ledgerStore.Insert(tx); err != nil {
			http.Error(w, fmt.Sprintf("trade: inserting: %v", err), http.StatusInternalServerError)
			return
		}
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// page: what remains after FIFO disposals (engine.OpenPositions), the
// market symbol mapped to it, and — when a live quote and a EUR rate
// were both available — its current market value. See SPEC.md §9.
//
// Quantity, CostBasis and MarketValue are decimal.Decimal.String()
// output; CostBasis and MarketValue are euro (engine.OpenPositions
// restates non-EUR lots at their transaction-date ECB rate; the quote
// is converted at today's rate). Note carries the reason instead of a
// value when a holding could not be priced or matched — the row is
// still shown, never hidden.
type portfolioPosition struct {
	Instrument  string
	Description string
	Symbol      string
	Quantity    string
	CostBasis   string
	MarketValue string
	Stale       bool
	Note        string
}

// label is this position's chart label: its human name when the export
// gave one, else its mapped symbol, else the raw instrument id.
func (p portfolioPosition) label() string {
	switch {
	case p.Description != "":
		return p.Description
	case p.Symbol != "":
		return p.Symbol
	default:
		return p.Instrument
	}
}

// portfolioData is what portfolioTemplate renders.
//
//   - Priced:   held, ticker-mapped, quote + EUR rate available — these
//     are the pie and the cost-vs-value bars, and TotalValue sums them.
//   - Unmapped: held but with no ticker yet — each gets a mapping form.
//   - Unpriced: held and mapped, but no quote or no EUR rate — shown
//     with the reason and a remap form (a wrong symbol is the usual
//     cause), excluded from every total.
//   - Errored:  engine.OpenPositions itself failed for the holding.
type portfolioData struct {
	Priced   []portfolioPosition
	Unmapped []portfolioPosition
	Unpriced []portfolioPosition
	Errored  []portfolioPosition

	TotalValue string
	TotalCost  string
	PricesAsOf string // "15:04", the oldest quote time across Priced; "" when none
	AnyStale   bool

	ChartDataJS template.JS
	Treemap     []treemapTile // SPEC §19 holdings map over Priced

	// Instruments are the keys the merge form offers; Merges are the
	// user-entered alias → canonical entries already on record.
	Instruments []string
	Merges      []portfolioMerge
}

type portfolioMerge struct {
	Alias     string
	Canonical string
}

type portfolioPieSlice struct {
	Label string `json:"label"`
	Value string `json:"valueEUR"`
}

type portfolioBar struct {
	Label       string `json:"label"`
	CostBasis   string `json:"costBasisEUR"`
	MarketValue string `json:"marketValueEUR"`
}

type portfolioChartData struct {
	Pie  []portfolioPieSlice `json:"pie"`
	Bars []portfolioBar      `json:"bars"`
}

// handlePortfolio renders the portfolio page (SPEC.md §9): every
// currently-held position (quantity still held > 0, per
// engine.OpenPositions), valued at a live market price converted to
// euro, as an allocation pie and cost-vs-value bars. It is always "as
// of now" — a ?year= query param (meaningful on the dashboard) is
// accepted and ignored here.
//
// Nothing about a price fetch can 500 this page or blank it: a missing
// quote or missing FX rate moves that one holding to a visible
// "couldn't value" list and drops it from the totals; a stale quote
// (served from cache because the providers were unreachable) renders
// with a marker and a "prices as of" stamp.
func (s *Server) handlePortfolio(w http.ResponseWriter, r *http.Request) {
	txs, err := s.ledgerStore.All()
	if err != nil {
		http.Error(w, fmt.Sprintf("loading transactions: %v", err), http.StatusInternalServerError)
		return
	}

	// Only buy/sell/rsu_vest events form a market position. Interest
	// credits (and dividends, unprocessed in v1) have no lots and no
	// price — SPEC §9 keeps them off this page entirely.
	var tradeTxs []ledger.Transaction
	for _, tx := range txs {
		switch tx.Type {
		case ledger.TypeBuy, ledger.TypeSell, ledger.TypeRSUVest:
			tradeTxs = append(tradeTxs, tx)
		}
	}

	byInstrument := map[string][]ledger.Transaction{}
	for _, tx := range tradeTxs {
		byInstrument[tx.Instrument] = append(byInstrument[tx.Instrument], tx)
	}

	mappings, err := s.tickerStore.All()
	if err != nil {
		http.Error(w, fmt.Sprintf("loading ticker mappings: %v", err), http.StatusInternalServerError)
		return
	}

	now := time.Now()
	var data portfolioData
	data.Instruments = distinctInstruments(tradeTxs)
	aliasMap, err := s.aliasStore.All()
	if err != nil {
		http.Error(w, fmt.Sprintf("loading instrument merges: %v", err), http.StatusInternalServerError)
		return
	}
	for alias, canonical := range aliasMap {
		data.Merges = append(data.Merges, portfolioMerge{Alias: alias, Canonical: canonical})
	}
	sort.Slice(data.Merges, func(i, j int) bool { return data.Merges[i].Alias < data.Merges[j].Alias })
	totalValue, totalCost := decimal.Zero, decimal.Zero
	var oldestAsOf time.Time

	for _, instrument := range distinctInstruments(tradeTxs) {
		holdingTxs := byInstrument[instrument]
		row := portfolioPosition{
			Instrument:  instrument,
			Description: holdingDescription(holdingTxs),
		}

		pos, err := engine.OpenPositions(holdingTxs)
		if err != nil {
			row.Note = err.Error()
			data.Errored = append(data.Errored, row)
			continue
		}
		if !pos.Quantity.IsPositive() {
			continue // nothing held — off the portfolio page
		}
		row.Quantity = pos.Quantity.String()
		row.CostBasis = pos.CostBasis.String()

		symbol, mapped := mappings[instrument]
		if !mapped {
			data.Unmapped = append(data.Unmapped, row)
			continue
		}
		row.Symbol = symbol

		quote, err := s.quoter.Quote(r.Context(), symbol)
		if err != nil {
			row.Note = fmt.Sprintf("no price available for %s: %v", symbol, err)
			data.Unpriced = append(data.Unpriced, row)
			continue
		}

		priceEUR, ok := s.toEUR(quote, now)
		if !ok {
			if strings.TrimSpace(quote.Currency) == "" {
				row.Note = fmt.Sprintf("%s returned a price but no currency — cannot convert to EUR", symbol)
			} else {
				row.Note = fmt.Sprintf("no EUR reference rate for %s (refresh internal/fx/eurofxref-hist.csv)", quote.Currency)
			}
			data.Unpriced = append(data.Unpriced, row)
			continue
		}

		marketValue := priceEUR.Mul(pos.Quantity)
		row.MarketValue = marketValue.String()
		row.Stale = quote.Stale

		totalValue = totalValue.Add(marketValue)
		totalCost = totalCost.Add(pos.CostBasis)
		if quote.Stale {
			data.AnyStale = true
		}
		if !quote.AsOf.IsZero() && (oldestAsOf.IsZero() || quote.AsOf.Before(oldestAsOf)) {
			oldestAsOf = quote.AsOf
		}
		data.Priced = append(data.Priced, row)
	}

	// Pie and bars, largest market value first.
	sort.SliceStable(data.Priced, func(i, j int) bool {
		return decimalOrZero(data.Priced[i].MarketValue).GreaterThan(decimalOrZero(data.Priced[j].MarketValue))
	})

	data.TotalValue = totalValue.String()
	data.TotalCost = totalCost.String()
	if !oldestAsOf.IsZero() {
		data.PricesAsOf = oldestAsOf.Format("15:04")
	}

	chartJS, err := portfolioChartDataJS(data.Priced)
	if err != nil {
		http.Error(w, fmt.Sprintf("building portfolio chart data: %v", err), http.StatusInternalServerError)
		return
	}
	data.ChartDataJS = chartJS
	data.Treemap = buildTreemap(data.Priced)

	if err := portfolioTemplate.Execute(w, data); err != nil {
		http.Error(w, fmt.Sprintf("rendering portfolio: %v", err), http.StatusInternalServerError)
	}
}

// toEUR converts a quote to a euro price-per-share. ok is false when
// the quote carries no currency (a fallback source that reports only a
// price) or when fx has no reference rate for that currency — the
// caller then lists the holding as unpriced rather than guessing.
func (s *Server) toEUR(quote prices.Quote, on time.Time) (decimal.Decimal, bool) {
	cur := strings.ToUpper(strings.TrimSpace(quote.Currency))
	switch cur {
	case "EUR":
		return quote.Price, true
	case "":
		return decimal.Zero, false
	}
	rate, err := s.rate(cur, on)
	if err != nil {
		return decimal.Zero, false
	}
	return quote.Price.Mul(rate), true
}

// decimalOrZero parses a decimal string, treating "" or an unparseable
// value as zero — used only to order the pie/bars by market value.
func decimalOrZero(s string) decimal.Decimal {
	d, err := decimal.NewFromString(s)
	if err != nil {
		return decimal.Zero
	}
	return d
}

// portfolioChartDataJS marshals the priced positions into the JSON the
// portfolio page's inline JS reads to draw the pie and the bars, in
// the order given (already sorted by market value, descending).
func portfolioChartDataJS(priced []portfolioPosition) (template.JS, error) {
	chart := portfolioChartData{
		Pie:  make([]portfolioPieSlice, 0, len(priced)),
		Bars: make([]portfolioBar, 0, len(priced)),
	}
	for _, p := range priced {
		chart.Pie = append(chart.Pie, portfolioPieSlice{Label: p.label(), Value: p.MarketValue})
		chart.Bars = append(chart.Bars, portfolioBar{
			Label:       p.label(),
			CostBasis:   p.CostBasis,
			MarketValue: p.MarketValue,
		})
	}
	b, err := json.Marshal(chart)
	if err != nil {
		return "", fmt.Errorf("marshaling portfolio chart data: %w", err)
	}
	return template.JS(b), nil
}

// handlePortfolioTicker records an instrument→market-symbol mapping:
// POST /portfolio/ticker with "instrument" and "symbol" form fields.
// It mirrors handleClassify — validate, store, redirect — and never
// guesses a symbol from the instrument name or ISIN (SPEC.md §6). The
// store's Upsert overwrites, so the same endpoint serves both the
// first mapping (Unmapped rows) and correcting a wrong one (the remap
// forms on the Priced and Unpriced rows). On success it redirects back
// to /portfolio; an empty instrument or symbol is a 400 that writes
// nothing.
func (s *Server) handlePortfolioTicker(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, fmt.Sprintf("parsing form: %v", err), http.StatusBadRequest)
		return
	}

	instrument := strings.TrimSpace(r.FormValue("instrument"))
	if instrument == "" {
		http.Error(w, "portfolio: instrument is required", http.StatusBadRequest)
		return
	}
	symbol := strings.TrimSpace(r.FormValue("symbol"))
	if symbol == "" {
		http.Error(w, "portfolio: symbol is required", http.StatusBadRequest)
		return
	}

	if err := s.tickerStore.Upsert(instrument, symbol); err != nil {
		http.Error(w, fmt.Sprintf("portfolio: mapping %s: %v", instrument, err), http.StatusInternalServerError)
		return
	}

	switch err := s.mergeBySymbol(instrument, symbol); {
	case errors.Is(err, aliases.ErrChain), errors.Is(err, aliases.ErrClassification):
		http.Error(w, fmt.Sprintf("portfolio: symbol saved, but %s was not merged with the other holding mapped to %s: %v", instrument, symbol, err), http.StatusBadRequest)
		return
	case err != nil:
		http.Error(w, fmt.Sprintf("portfolio: merging %s: %v", instrument, err), http.StatusInternalServerError)
		return
	}

	http.Redirect(w, r, "/portfolio", http.StatusSeeOther)
}

// mergeBySymbol merges instrument into any other holding the user has
// mapped to the same market symbol (SXR8.DE for both an ISIN-keyed and
// a ticker-keyed import of one fund). The symbols are user-entered, so
// this is the user's own statement that the two are one security, not
// an inference; it is recorded as an ordinary, reversible alias entry
// with the same guards (SPEC.md §17). The holding that already carried
// the symbol is kept as the canonical key, unless the newly mapped one
// already has merges of its own.
func (s *Server) mergeBySymbol(instrument, symbol string) error {
	mappings, err := s.tickerStore.All()
	if err != nil {
		return err
	}
	aliasMap, err := s.aliasStore.All()
	if err != nil {
		return err
	}
	resolve := func(k string) string {
		if c, ok := aliasMap[k]; ok {
			return c
		}
		return k
	}
	hasAliases := func(k string) bool {
		for _, c := range aliasMap {
			if c == k {
				return true
			}
		}
		return false
	}

	mine := resolve(instrument)
	for other, sym := range mappings {
		if other == instrument || !strings.EqualFold(sym, symbol) {
			continue
		}
		theirs := resolve(other)
		if theirs == mine {
			continue
		}
		from, into := mine, theirs
		if hasAliases(mine) && !hasAliases(theirs) {
			from, into = theirs, mine
		}
		if err := s.aliasStore.Merge(from, into); err != nil {
			return err
		}
		return nil
	}
	return nil
}

// handlePortfolioMerge records that one instrument key is the same
// security as another: POST /portfolio/merge with "alias" and
// "canonical". Both must already appear in the ledger; the store
// refuses self-merges, chains and mismatched classifications (400).
// Nothing is guessed — the user picks both keys (SPEC.md §17).
func (s *Server) handlePortfolioMerge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, fmt.Sprintf("parsing form: %v", err), http.StatusBadRequest)
		return
	}
	alias := strings.TrimSpace(r.FormValue("alias"))
	canonical := strings.TrimSpace(r.FormValue("canonical"))
	if alias == "" || canonical == "" {
		http.Error(w, "portfolio: alias and canonical are required", http.StatusBadRequest)
		return
	}

	txs, err := s.ledgerStore.All()
	if err != nil {
		http.Error(w, fmt.Sprintf("loading transactions: %v", err), http.StatusInternalServerError)
		return
	}
	known := map[string]bool{}
	for _, tx := range txs {
		known[tx.Instrument] = true
	}
	if !known[alias] || !known[canonical] {
		http.Error(w, "portfolio: both instruments must exist in the ledger", http.StatusBadRequest)
		return
	}

	switch err := s.aliasStore.Merge(alias, canonical); {
	case errors.Is(err, aliases.ErrSelf), errors.Is(err, aliases.ErrChain), errors.Is(err, aliases.ErrClassification):
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	case err != nil:
		http.Error(w, fmt.Sprintf("portfolio: merging %s: %v", alias, err), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/portfolio", http.StatusSeeOther)
}

// handlePortfolioUnmerge undoes a merge: POST /portfolio/unmerge with
// "alias".
func (s *Server) handlePortfolioUnmerge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, fmt.Sprintf("parsing form: %v", err), http.StatusBadRequest)
		return
	}
	alias := strings.TrimSpace(r.FormValue("alias"))
	if alias == "" {
		http.Error(w, "portfolio: alias is required", http.StatusBadRequest)
		return
	}
	if err := s.aliasStore.Unmerge(alias); err != nil {
		http.Error(w, fmt.Sprintf("portfolio: %v", err), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/portfolio", http.StatusSeeOther)
}

type importResultData struct {
	Filename string
	Platform string
	Inserted int
	Skipped  int
	Warnings []string
}

var importResultTemplate = template.Must(template.New("import-result").Parse(pageShell("taxman: import result", "dashboard", `<div class="page-head"><h1>Imported {{.Filename}} ({{.Platform}})</h1></div>
<section class="card">
<p>{{.Inserted}} new transaction(s), {{.Skipped}} already present.</p>
<h3>Warnings</h3>
<ul class="audit-list">
{{range .Warnings}}<li>{{.}}</li>
{{end}}
</ul>
<p><a href="/">&larr; back to dashboard</a></p>
</section>`)))

// holdingDescription returns the first non-empty Description across
// txs (typically the source export's own product name / ticker for
// this instrument), or "" if none of them had one. Different
// transactions for the same instrument could in principle carry
// differently-worded descriptions across platforms; the first one
// found is good enough for a display label, not itself a value
// anything computes from.
func holdingDescription(txs []ledger.Transaction) string {
	for _, tx := range txs {
		if tx.Description != "" {
			return tx.Description
		}
	}
	return ""
}

// formatEUR renders a decimal string (as produced by
// decimal.Decimal.String) as a euro amount: a "€" prefix, two
// decimal places, and thousands separators — "1234.5" becomes
// "€1,234.50". Every figure the engine produces is already in euro
// (non-EUR transactions are restated at their transaction-date ECB
// rate before matching — see internal/engine); this is display only.
// An empty string stays empty, so a holding with no P&L computed
// shows a blank cell rather than "€0.00"; a value that doesn't parse
// is passed through unchanged.
//
// The result is wrapped in <span class="money"> so the nav's "Blur €"
// privacy toggle (see pageShell) can obscure every figure on the page
// at once. It returns template.HTML, so it must only ever wrap
// content that is safe to emit unescaped — digits, separators, and a
// currency sign from groupThousands, or an HTML-escaped fallback.
func formatEUR(s string) template.HTML {
	if s == "" {
		return ""
	}
	d, err := decimal.NewFromString(s)
	if err != nil {
		return template.HTML(template.HTMLEscapeString(s))
	}
	return money("€" + groupThousands(d.StringFixed(2)))
}

// money wraps an already-safe figure string in the .money span the
// privacy toggle blurs. inner must contain no HTML metacharacters —
// callers pass formatted numbers only.
func money(inner string) template.HTML {
	return template.HTML(`<span class="money">` + inner + `</span>`)
}

// formatGainPct renders value's gain or loss against cost as a signed
// percentage — "+12.3%", "-4.5%" — for the portfolio P&L column. Both
// are decimal.Decimal.String output in euro. A zero or unparseable
// cost basis yields "" (no meaningful percentage), shown as a blank
// cell. Like formatEUR the result is a blur-able .money span.
func formatGainPct(cost, value string) template.HTML {
	c, err := decimal.NewFromString(cost)
	if err != nil || c.IsZero() {
		return ""
	}
	v, err := decimal.NewFromString(value)
	if err != nil {
		return ""
	}
	pct := v.Sub(c).Div(c).Mul(decimal.NewFromInt(100)).StringFixed(1)
	if !strings.HasPrefix(pct, "-") {
		pct = "+" + pct
	}
	cls := "money gain-pos"
	if strings.HasPrefix(pct, "-") {
		cls = "money gain-neg"
	}
	return template.HTML(`<span class="` + cls + `">` + pct + `%</span>`)
}

// groupThousands inserts thousands separators into the integer part
// of a plain decimal string in [-]int[.frac] form, as produced by
// decimal.Decimal.StringFixed: "-1234.50" becomes "-1,234.50".
func groupThousands(s string) string {
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	}
	intPart, fracPart := s, ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		intPart, fracPart = s[:i], s[i:]
	}
	n := len(intPart)
	if n <= 3 {
		return sign + intPart + fracPart
	}

	var b strings.Builder
	lead := n % 3
	if lead > 0 {
		b.WriteString(intPart[:lead])
		b.WriteByte(',')
	}
	for i := lead; i < n; i += 3 {
		b.WriteString(intPart[i : i+3])
		if i+3 < n {
			b.WriteByte(',')
		}
	}
	return sign + b.String() + fracPart
}

// distinctInstruments returns the sorted, de-duplicated set of
// instruments across txs.
func distinctInstruments(txs []ledger.Transaction) []string {
	seen := map[string]bool{}
	for _, tx := range txs {
		seen[tx.Instrument] = true
	}
	out := make([]string, 0, len(seen))
	for instrument := range seen {
		out = append(out, instrument)
	}
	sort.Strings(out)
	return out
}

// distinctYears returns the calendar years that have at least one
// transaction, most recent first — the option list for the
// dashboard's tax-year selector.
func distinctYears(txs []ledger.Transaction) []int {
	seen := map[int]bool{}
	for _, tx := range txs {
		seen[tx.Date.Year()] = true
	}
	out := make([]int, 0, len(seen))
	for year := range seen {
		out = append(out, year)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(out)))
	return out
}

// interestCreditRow is one hand-entered interest credit shown on the
// dashboard, with its row id so the edit and delete forms can target
// it. Date is YYYY-MM-DD; Amount is the credited euro amount as a
// plain decimal string; Source is the user's own name for the account
// it was paid on. All three pre-fill the edit form, and all three are
// correctable there.
type interestCreditRow struct {
	ID     int64
	Date   string
	Amount string
	Source string
}

// anniversaryRow is one 8-year deemed-disposal boundary on the
// dashboard's schedule: which lot, when, how many units, and whether
// the market value it needs has been entered yet. A reached
// anniversary with no value is what blocks a holding from computing at
// all, so it is shown first and shown loudly.
type anniversaryRow struct {
	Instrument   string
	Description  string
	LotAcquired  string
	Date         string
	Quantity     string
	Reached      bool
	Countdown    string // "in N days" / "tomorrow" for an upcoming row; "" once reached
	HaveValue    bool
	ValuePerUnit string
	Currency     string
}

type dashboardData struct {
	Holdings          []holdingRow
	Anniversaries     []anniversaryRow
	NeedValues        int // reached anniversaries with no value on record
	Platforms         []string
	Summary           dashboardSummary
	InterestCredits   []interestCreditRow
	InterestSources   []string   // account names already used, suggested on the entry form
	InterestBatchRows []struct{} // blank grid rows to render; only the count matters
	ChartDataJS       template.JS

	TradeHoldings  []tradeHolding
	TradeBatchRows []struct{} // blank grid rows to render; only the count matters
	ManualTrades   []manualTradeRow
	// Years is the tax-year selector's options (descending);
	// SelectedYear is the active filter, 0 meaning "all years".
	Years        []int
	SelectedYear int
}

type auditDetailData struct {
	Instrument string
	Records    []audit.Record
}

var dashboardTemplate = template.Must(template.New("dashboard").Funcs(template.FuncMap{
	"eur": formatEUR,
}).Parse(pageShell("taxman", "dashboard", `<div class="page-head"><h1>Dashboard</h1></div>

<section class="card">
<h2>Import transactions</h2>
<form class="form-row" action="/import" method="post" enctype="multipart/form-data">
<label>File: <input type="file" name="file" required></label>
<label>Platform:
<select name="platform">
<option value="">auto-detect</option>
{{range .Platforms}}<option value="{{.}}">{{.}}</option>{{end}}
</select>
</label>
<button type="submit">Import</button>
</form>
</section>

<section class="card">
<h2>Tax year</h2>
<form class="form-row" action="/" method="get">
<label>Show figures for:
<select name="year" onchange="this.form.submit()">
<option value="" {{if eq .SelectedYear 0}}selected{{end}}>All years</option>
{{range .Years}}<option value="{{.}}" {{if eq $.SelectedYear .}}selected{{end}}>{{.}}</option>{{end}}
</select>
</label>
<noscript><button type="submit">Show</button></noscript>
</form>
</section>

<section class="card">
<h2>Running liability by tax type{{if .SelectedYear}} — {{.SelectedYear}}{{else}} — all years{{end}}</h2>
<table class="data">
<thead><tr><th>Tax type</th><th>Interest</th><th>Tax due</th></tr></thead>
<tbody>
<tr><td>CGT</td><td></td><td>{{if .Summary.CGTError}}<strong>error: {{.Summary.CGTError}}</strong>{{else}}{{eur .Summary.CGTTaxDue}}{{end}}</td></tr>
<tr><td>Exit tax</td><td></td><td>{{eur .Summary.ExitTaxTaxDue}}</td></tr>
{{if .Summary.ExitTaxRefundDue}}<tr><td>Exit tax repayable (deemed-disposal tax already paid)</td><td></td><td>&minus;{{eur .Summary.ExitTaxRefundDue}}</td></tr>{{end}}
<tr><td>DIRT</td><td>{{eur .Summary.DIRTInterest}}</td><td>{{if .Summary.DIRTError}}<strong>error: {{.Summary.DIRTError}}</strong>{{else}}{{eur .Summary.DIRTTaxDue}}{{end}}</td></tr>
<tr><th>Total</th><th></th><th>{{eur .Summary.TotalLiability}}</th></tr>
</tbody>
</table>
{{if .Summary.CGTAllYears}}<p><em>CGT shown is the sum of each tax year's charge — every year has its own &euro;1,270 exemption and loss carry-forward. Pick a tax year above for the year-level breakdown.</em></p>{{end}}
{{if .Summary.CGTDetail}}
<h3>CGT &mdash; {{.SelectedYear}} (one &euro;1,270 exemption; gains and losses netted across all holdings)</h3>
<table class="data">
<tbody>
<tr><td>Net chargeable gain (gains less losses, all holdings)</td><td>{{eur .Summary.CGTNetChargeableGain}}</td></tr>
<tr><td>Loss brought forward, used this year</td><td>{{eur .Summary.CGTLossBroughtForwardUsed}}</td></tr>
<tr><td>Annual exemption used</td><td>{{eur .Summary.CGTAnnualExemptionUsed}}</td></tr>
<tr><td>Taxable gain</td><td>{{eur .Summary.CGTTaxableGain}}</td></tr>
<tr><th>CGT due</th><th>{{eur .Summary.CGTTaxDue}}</th></tr>
<tr><td>Loss carried forward to later years</td><td>{{eur .Summary.CGTLossCarriedForward}}</td></tr>
</tbody>
</table>
{{end}}
</section>

<section class="card">
<h2>8-year deemed disposals{{if .NeedValues}} &mdash; {{.NeedValues}} awaiting a market value{{end}}</h2>
<p>A fund lot is taxed every 8 years whether or not it is sold (TCA 1997 s.747E(6)). The charge is the value of the units on the anniversary less their original cost. taxman has no historical price source and will not estimate that value &mdash; enter it below, and the holding computes.</p>
{{if .Anniversaries}}
<table class="data">
<thead><tr><th>Anniversary</th><th>Holding</th><th>Lot acquired</th><th>Units</th><th>Status</th><th>Value per unit</th></tr></thead>
<tbody>
{{range .Anniversaries}}
<tr>
<td>{{.Date}}</td>
<td>{{if .Description}}{{.Description}} ({{.Instrument}}){{else}}{{.Instrument}}{{end}}</td>
<td>{{.LotAcquired}}</td>
<td>{{.Quantity}}</td>
<td>{{if not .Reached}}upcoming{{if .Countdown}} ({{.Countdown}}){{end}}{{else if .HaveValue}}charged{{else}}<strong>needs a market value</strong>{{end}}</td>
<td>
{{if .Reached}}
{{if .HaveValue}}{{.ValuePerUnit}} {{.Currency}}{{end}}
<form class="form-row" action="/valuations" method="post">
<input type="hidden" name="instrument" value="{{.Instrument}}">
<input type="hidden" name="date" value="{{.Date}}">
<input type="text" name="value" size="10" placeholder="per unit" required>
<input type="text" name="currency" size="4" value="EUR">
<button type="submit">{{if .HaveValue}}Correct{{else}}Save{{end}}</button>
</form>
{{else}}
&mdash;
{{end}}
</td>
</tr>
{{end}}
</tbody>
</table>
{{else}}
<p><em>No fund lot has an 8-year anniversary yet. Classify a holding EXIT_TAX_FUND for its lots to appear here.</em></p>
{{end}}
{{if .Anniversaries}}<p class="muted"><a href="/anniversaries.ics">Add upcoming anniversaries to your calendar (.ics)</a> &mdash; holding name and date only, with reminders 30 and 7 days before; no quantities or values.</p>{{end}}
</section>

<section class="card">
<h2>Log interest payments</h2>
<form action="/interest" method="post">
<div class="form-row">
<label>Account: <input type="text" name="source" list="interest-sources" placeholder="Rainy day savings" required></label>
<datalist id="interest-sources">
{{range .InterestSources}}<option value="{{.}}"></option>{{end}}
</datalist>
</div>
<table class="data" id="interest-batch">
<thead><tr><th>Date</th><th>Amount (EUR)</th></tr></thead>
<tbody>
{{range .InterestBatchRows}}<tr><td><input type="date" name="date"></td><td><input type="text" name="amount" inputmode="decimal" placeholder="0.00"></td></tr>
{{end}}</tbody>
</table>
<div class="form-row">
<button type="button" onclick="addInterestRow()">Add row</button>
<button type="submit">Log interest</button>
</div>
</form>
<script>
function addInterestRow() {
	var body = document.querySelector('#interest-batch tbody');
	var row = body.rows[0].cloneNode(true);
	row.querySelectorAll('input').forEach(function (input) { input.value = ''; });
	body.appendChild(row);
}
</script>
</section>

<section class="card">
<h2>Log trade</h2>
<form action="/trade" method="post">
<table class="data" id="trade-batch">
<thead><tr><th>Type</th><th>Holding</th><th>or new instrument</th><th>Classification (new only)</th><th>Date</th><th>Quantity</th><th>Price per unit</th><th>Currency</th></tr></thead>
<tbody>
{{range .TradeBatchRows}}<tr>
<td><select name="kind"><option value="buy">Buy</option><option value="sell">Sell</option></select></td>
<td><select name="instrument"><option value="">&mdash;</option>{{range $.TradeHoldings}}<option value="{{.Key}}">{{.Label}}</option>{{end}}</select></td>
<td><input type="text" name="new_instrument" placeholder="ISIN or ticker"></td>
<td><select name="classification"><option value="">&mdash;</option><option value="CGT_ASSET">CGT_ASSET</option><option value="EXIT_TAX_FUND">EXIT_TAX_FUND</option></select></td>
<td><input type="date" name="date"></td>
<td><input type="text" name="quantity" inputmode="decimal"></td>
<td><input type="text" name="price" inputmode="decimal" placeholder="0.00"></td>
<td><input type="text" name="currency" placeholder="EUR"></td>
</tr>
{{end}}</tbody>
</table>
<div class="form-row">
<button type="button" onclick="addTradeRow()">Add row</button>
<button type="submit">Log trades</button>
</div>
</form>
<script>
function addTradeRow() {
	var body = document.querySelector('#trade-batch tbody');
	var row = body.rows[0].cloneNode(true);
	row.querySelectorAll('input').forEach(function (input) { input.value = ''; });
	row.querySelectorAll('select').forEach(function (select) { select.selectedIndex = 0; });
	body.appendChild(row);
}
</script>
<p class="muted">Buys and sells are matched FIFO like imported trades and restated to euro at the trade-date rate. A sell larger than what you hold on that date is refused. Fees not included &mdash; taxman does not model them yet, so a trade logged here carries no fee, same as an imported one. Pick an existing holding, or type a new instrument (an ISIN or a ticker) and say how it is taxed &mdash; taxman never guesses that. Leave blank rows empty.</p>
</section>

<section class="card">
<h2>Log RSU vest</h2>
<form class="form-row" action="/rsu" method="post">
<label>Symbol: <input type="text" name="symbol" placeholder="ACME" required></label>
<label>Vest date: <input type="date" name="date" required></label>
<label>Quantity: <input type="text" name="quantity" inputmode="decimal" required></label>
<label>FMV per share: <input type="text" name="fmv" inputmode="decimal" placeholder="0.00" required></label>
<label>Currency: <input type="text" name="currency" value="USD" required></label>
<button type="submit">Log vest</button>
</form>
<p class="muted">The vest is the CGT acquisition event: cost basis is this fair market value, restated to euro at the vest-date rate. Set the holding to <code>CGT_ASSET</code> once it appears below.</p>
</section>

<section class="card">
<details class="disclosure">
<summary>Manual trades logged{{if .ManualTrades}} ({{len .ManualTrades}}){{end}}</summary>
<div class="disclosure-body">
{{if .ManualTrades}}
<table class="data">
<thead><tr><th>Instrument</th><th>Kind</th><th>Date</th><th>Quantity</th><th>Price</th><th>Currency</th><th></th><th></th></tr></thead>
<tbody>
{{range .ManualTrades}}
<tr>
<td><span class="sensitive">{{.Instrument}}</span></td>
<td><select form="mt-{{.ID}}" name="kind"><option value="buy"{{if eq .Kind "buy"}} selected{{end}}>Buy</option><option value="sell"{{if eq .Kind "sell"}} selected{{end}}>Sell</option></select></td>
<td><input form="mt-{{.ID}}" type="date" name="date" value="{{.Date}}" required></td>
<td><input form="mt-{{.ID}}" class="sensitive" type="text" name="quantity" inputmode="decimal" value="{{.Quantity}}" required></td>
<td><input form="mt-{{.ID}}" class="money" type="text" name="price" inputmode="decimal" value="{{.Price}}" required></td>
<td><input form="mt-{{.ID}}" type="text" name="currency" value="{{.Currency}}" size="4" required></td>
<td>
<form id="mt-{{.ID}}" action="/trade/update" method="post">
<input type="hidden" name="id" value="{{.ID}}">
<button type="submit">Save</button>
</form>
</td>
<td>
<form action="/trade/delete" method="post" onsubmit="return confirm('Delete this trade?')">
<input type="hidden" name="id" value="{{.ID}}">
<button type="submit">Delete</button>
</form>
</td>
</tr>
{{end}}
</tbody>
</table>
<p class="muted">Only trades typed in here can be edited or deleted; imported rows are never changed. A change that would leave a sale larger than the quantity held is refused.</p>
{{else}}
<p>No manual trades logged yet.</p>
{{end}}
</div>
</details>
</section>

<section class="card">
<details class="disclosure">
<summary>Interest credits logged{{if .InterestCredits}} ({{len .InterestCredits}}){{end}}</summary>
<div class="disclosure-body">
{{if .InterestCredits}}
<table class="data">
<thead><tr><th>Account</th><th>Date</th><th>Amount (EUR)</th><th></th><th></th></tr></thead>
<tbody>
{{range .InterestCredits}}
<tr>
<td><input form="ic-{{.ID}}" type="text" name="source" list="interest-sources" value="{{.Source}}" required></td>
<td><input form="ic-{{.ID}}" type="date" name="date" value="{{.Date}}" required></td>
<td><input form="ic-{{.ID}}" class="money" type="text" name="amount" value="{{.Amount}}" required></td>
<td>
<form id="ic-{{.ID}}" action="/interest/update" method="post">
<input type="hidden" name="id" value="{{.ID}}">
<button type="submit">Save</button>
</form>
</td>
<td>
<form action="/interest/delete" method="post" onsubmit="return confirm('Delete this interest credit?')">
<input type="hidden" name="id" value="{{.ID}}">
<button type="submit">Delete</button>
</form>
</td>
</tr>
{{end}}
</tbody>
</table>
{{else}}
<p>No interest credits logged yet.</p>
{{end}}
</div>
</details>
</section>

<section class="card">
<h2>Liability by tax type</h2>
<div class="chart-card"><canvas id="liability-chart"></canvas></div>
</section>

<section class="card">
<h2>P&amp;L over time{{if .SelectedYear}} — {{.SelectedYear}}{{end}}</h2>
<div class="chart-card"><canvas id="pnl-chart"></canvas></div>
</section>

<section class="card">
<h2>Holdings{{if .SelectedYear}} — {{.SelectedYear}}{{end}}</h2>
<table class="data">
<thead><tr><th>Instrument</th><th>Classification</th><th>Set classification</th><th>Realised gain</th><th>Taxable gain</th><th>Tax due</th><th></th></tr></thead>
<tbody>
{{range .Holdings}}
<tr>
<td>{{if .Description}}{{.Description}} ({{.Instrument}}){{else}}{{.Instrument}}{{end}}</td>
<td>
{{if .Unclassified}}<strong>UNCLASSIFIED</strong>{{else}}{{.Classification}}{{end}}
</td>
<td>
<form action="/classify" method="post">
<input type="hidden" name="instrument" value="{{.Instrument}}">
<select name="classification">
<option value="CGT_ASSET" {{if eq (print .Classification) "CGT_ASSET"}}selected{{end}}>CGT_ASSET</option>
<option value="EXIT_TAX_FUND" {{if eq (print .Classification) "EXIT_TAX_FUND"}}selected{{end}}>EXIT_TAX_FUND</option>
</select>
<button type="submit">Set</button>
</form>
</td>
{{if .ComputeError}}
<td colspan="3"><strong>error: {{.ComputeError}}</strong></td>
{{else}}
<td>{{eur .RealisedGain}}</td>
<td>{{if eq .Kind "cgt"}}&mdash;{{else}}{{eur .TaxableGain}}{{end}}</td>
<td>{{if eq .Kind "cgt"}}&mdash;{{else}}{{eur .TaxDue}}{{if .DeemedCharges}}<br><small>incl. {{.DeemedCharges}} 8-year deemed disposal(s)</small>{{end}}{{if .RefundDue}}<br><small>{{eur .RefundDue}} repayable</small>{{end}}{{end}}</td>
{{end}}
<td><a href="/audit/{{.Instrument}}">audit trail</a></td>
</tr>
{{end}}
</tbody>
</table>
</section>

<script src="https://cdn.jsdelivr.net/npm/chart.js@4.4.4/dist/chart.umd.min.js"></script>
<script>
const dashboardData = {{.ChartDataJS}};
themeCharts();
new Chart(document.getElementById("liability-chart"), {
	type: "bar",
	data: {
		labels: ["CGT", "Exit tax", "DIRT"],
		datasets: [{
			label: "Tax due (EUR)",
			data: [
				parseFloat(dashboardData.cgtTaxDue),
				parseFloat(dashboardData.exitTaxTaxDue),
				parseFloat(dashboardData.dirtTaxDue),
			],
			backgroundColor: chartPalette,
			borderRadius: 4,
			maxBarThickness: 72,
		}],
	},
	options: chartOptions({legend: false}),
});
new Chart(document.getElementById("pnl-chart"), {
	type: "line",
	data: {
		labels: dashboardData.pnlSeries.map(p => p.date),
		datasets: [{
			label: "Cumulative realized gain (EUR)",
			data: dashboardData.pnlSeries.map(p => parseFloat(p.cumulativeGain)),
			borderColor: chartPalette[0],
			backgroundColor: chartFill,
			fill: true,
			tension: 0.25,
			pointRadius: 2,
			borderWidth: 2,
		}],
	},
	options: chartOptions({legend: false}),
});
</script>
`)))

var portfolioTemplate = template.Must(template.New("portfolio").Funcs(template.FuncMap{
	"eur":     formatEUR,
	"gainpct": formatGainPct,
}).Parse(pageShell("taxman: portfolio", "portfolio", `<div class="page-head"><h1>Portfolio</h1></div>

<section class="card">
<p>
Total market value: <strong>{{eur .TotalValue}}</strong>
(cost basis {{eur .TotalCost}}){{with gainpct .TotalCost .TotalValue}} &middot; {{.}} vs cost{{end}}
{{if .PricesAsOf}}<br>Prices as of {{.PricesAsOf}}.{{end}}
{{if .AnyStale}}<br><strong>Some prices are stale</strong> — served from cache because a price source was unreachable.{{end}}
{{if .Unpriced}}<br><strong>Some holdings could not be valued</strong> and are excluded from the totals and charts — see below.{{end}}
</p>
</section>

<section class="card" id="trend-card">
<h2>Market trend since first purchase</h2>
<div class="trend-controls">
<div class="seg" role="group" aria-label="Measure" data-group="mode">
<button type="button" data-value="pct" aria-pressed="true">% price change</button>
<button type="button" data-value="value" aria-pressed="false">Value &euro;</button>
</div>
<div class="seg" role="group" aria-label="Range" data-group="range">
<button type="button" data-value="1d" aria-pressed="false">1D</button>
<button type="button" data-value="1w" aria-pressed="false">1W</button>
<button type="button" data-value="1m" aria-pressed="false">1M</button>
<button type="button" data-value="3m" aria-pressed="false">3M</button>
<button type="button" data-value="6m" aria-pressed="false">6M</button>
<button type="button" data-value="ytd" aria-pressed="false">YTD</button>
<button type="button" data-value="1y" aria-pressed="false">1Y</button>
<button type="button" data-value="3y" aria-pressed="false">3Y</button>
<button type="button" data-value="all" aria-pressed="true">All</button>
</div>
<div class="seg" role="group" aria-label="Series" data-group="show">
<button type="button" data-value="all" aria-pressed="true">Overall + holdings</button>
<button type="button" data-value="overall" aria-pressed="false">Overall only</button>
</div>
</div>
<div class="trend-summary" id="trend-summary"></div>
<div class="chart-card chart-tall"><canvas id="portfolio-trend" aria-label="Portfolio market trend chart" role="img"></canvas></div>
<p class="muted" id="trend-status">Loading price history&hellip;</p>
<p class="muted">Each holding's line is its euro market price change since the day it was first bought; buying more or selling doesn't move it. <strong>Overall</strong> chains each day's quantity-weighted price move of what was held, so new money in isn't counted as a gain. Inside a shorter range, lines restart at 0% from the range's start; 1D and 1W use intraday prices over the last 24 hours and 7 days. Click a legend entry to hide or show a line. <em>Value &euro;</em> plots market value against the cost basis of open lots.</p>
<ul class="audit-list" id="trend-notes"></ul>
<div id="trend-missing"></div>
</section>

{{if .Priced}}
{{if .Treemap}}
<section class="card">
<h2>Holdings map</h2>
<p class="muted">Area is market value; colour is gain or loss against cost (full colour at &plusmn;30%).</p>
<div class="treemap" role="list">
{{range .Treemap}}<div class="tm-tile {{.Class}}" role="listitem" title="{{.Title}}" style="{{.Style}}">{{if .Label}}<span class="tm-label">{{.Label}}</span>{{with .Pct}}<span class="money tm-pct">{{.}}</span>{{end}}{{end}}</div>
{{end}}</div>
</section>
{{end}}

<section class="card">
<h2>Allocation by market value</h2>
<div class="chart-card"><canvas id="portfolio-pie"></canvas></div>
</section>

<section class="card">
<h2>Cost basis vs market value</h2>
<div class="chart-card"><canvas id="portfolio-bars"></canvas></div>
</section>

<section class="card">
<h2>Holdings</h2>
<table class="data">
<thead><tr><th>Instrument</th><th>Symbol</th><th>Quantity</th><th>Cost basis</th><th>Market value</th><th>P&amp;L</th><th>Remap</th></tr></thead>
<tbody>
{{range .Priced}}
<tr>
<td>{{if .Description}}{{.Description}} ({{.Instrument}}){{else}}{{.Instrument}}{{end}}</td>
<td><span class="sensitive">{{.Symbol}}</span></td>
<td><span class="sensitive">{{.Quantity}}</span></td>
<td>{{eur .CostBasis}}</td>
<td>{{eur .MarketValue}}{{if .Stale}} <strong>(stale)</strong>{{end}}</td>
<td>{{gainpct .CostBasis .MarketValue}}</td>
<td>
<form action="/portfolio/ticker" method="post">
<input type="hidden" name="instrument" value="{{.Instrument}}">
<input class="sensitive" type="text" name="symbol" value="{{.Symbol}}" required>
<button type="submit">Remap</button>
</form>
</td>
</tr>
{{end}}
</tbody>
</table>
</section>
{{else}}
<section class="card">
<p>No held position has both a ticker mapping and a live price yet.</p>
</section>
{{end}}

<section class="card">
<h2>Held positions without a ticker</h2>
{{if .Unmapped}}
<p>Add a market symbol so these can be valued (e.g. <code>AAPL</code>, <code>VWRL.L</code>).</p>
<table class="data">
<thead><tr><th>Instrument</th><th>Quantity</th><th>Cost basis</th><th>Ticker</th></tr></thead>
<tbody>
{{range .Unmapped}}
<tr>
<td>{{if .Description}}{{.Description}} ({{.Instrument}}){{else}}{{.Instrument}}{{end}}</td>
<td><span class="sensitive">{{.Quantity}}</span></td>
<td>{{eur .CostBasis}}</td>
<td>
<form action="/portfolio/ticker" method="post">
<input type="hidden" name="instrument" value="{{.Instrument}}">
<input type="text" name="symbol" placeholder="AAPL" required>
<button type="submit">Map</button>
</form>
</td>
</tr>
{{end}}
</tbody>
</table>
{{else}}
<p>Every held position has a ticker mapped.</p>
{{end}}
</section>

{{if .Unpriced}}
<section class="card">
<h2>Could not value these positions</h2>
<p>A wrong symbol is the usual cause — correct it below (e.g. <code>GOOGL</code>, not <code>GOOGL:NASDAQ</code>).</p>
<table class="data">
<thead><tr><th>Instrument</th><th>Quantity</th><th>Cost basis</th><th>Reason</th><th>Remap</th></tr></thead>
<tbody>
{{range .Unpriced}}
<tr>
<td>{{if .Description}}{{.Description}} ({{.Instrument}}){{else}}{{.Instrument}}{{end}}</td>
<td><span class="sensitive">{{.Quantity}}</span></td>
<td>{{eur .CostBasis}}</td>
<td><strong>{{.Note}}</strong></td>
<td>
<form action="/portfolio/ticker" method="post">
<input type="hidden" name="instrument" value="{{.Instrument}}">
<input class="sensitive" type="text" name="symbol" value="{{.Symbol}}" required>
<button type="submit">Remap</button>
</form>
</td>
</tr>
{{end}}
</tbody>
</table>
</section>
{{end}}

<section class="card">
<h2>Same security under two keys</h2>
<p>Imports key a holding by ISIN or by ticker. If two rows are one fund, give them the same symbol (they merge automatically) or merge one into the other here: their lots are then matched together, oldest first. Both must be classified the same way.</p>
{{if .Instruments}}
<form class="form-row" action="/portfolio/merge" method="post">
<label>Merge <select name="alias">{{range .Instruments}}<option>{{.}}</option>{{end}}</select></label>
<label>into <select name="canonical">{{range .Instruments}}<option>{{.}}</option>{{end}}</select></label>
<button type="submit">Merge</button>
</form>
{{end}}
{{if .Merges}}
<table class="data">
<thead><tr><th>Merged</th><th>Read as</th><th></th></tr></thead>
<tbody>
{{range .Merges}}
<tr><td>{{.Alias}}</td><td>{{.Canonical}}</td>
<td><form action="/portfolio/unmerge" method="post"><input type="hidden" name="alias" value="{{.Alias}}"><button type="submit">Unmerge</button></form></td></tr>
{{end}}
</tbody>
</table>
{{end}}
</section>

{{if .Errored}}
<section class="card">
<h2>Could not read these positions</h2>
<ul class="audit-list">
{{range .Errored}}
<li>{{if .Description}}{{.Description}} ({{.Instrument}}){{else}}{{.Instrument}}{{end}}: <strong>{{.Note}}</strong></li>
{{end}}
</ul>
</section>
{{end}}

<script src="https://cdn.jsdelivr.net/npm/chart.js@4.4.4/dist/chart.umd.min.js"></script>
<script>
themeCharts();
`+portfolioTrendJS+`
</script>
{{if .Priced}}
<script>
const portfolioData = {{.ChartDataJS}};
new Chart(document.getElementById("portfolio-pie"), {
	type: "pie",
	data: {
		labels: portfolioData.pie.map(s => s.label),
		datasets: [{
			label: "Market value (EUR)",
			data: portfolioData.pie.map(s => parseFloat(s.valueEUR)),
			backgroundColor: chartPalette,
			borderColor: cssVar("--surface", "#fff"),
			borderWidth: 2,
		}],
	},
	options: chartOptions({legend: true, scales: false}),
});
new Chart(document.getElementById("portfolio-bars"), {
	type: "bar",
	data: {
		labels: portfolioData.bars.map(b => b.label),
		datasets: [
			{ label: "Cost basis (EUR)", data: portfolioData.bars.map(b => parseFloat(b.costBasisEUR)), backgroundColor: chartPalette[5], borderRadius: 4 },
			{ label: "Market value (EUR)", data: portfolioData.bars.map(b => parseFloat(b.marketValueEUR)), backgroundColor: chartPalette[0], borderRadius: 4 },
		],
	},
	options: chartOptions({legend: true}),
});
</script>
{{end}}
`)))

var auditDetailTemplate = template.Must(template.New("audit").Parse(pageShell("taxman audit: {{.Instrument}}", "", `<div class="page-head"><h1>Audit trail: {{.Instrument}}</h1></div>
<section class="card">
<ul class="audit-list">
{{range .Records}}
<li>
{{.Kind}} on {{.DisposalDate.Format "2006-01-02"}}: liability {{.LiabilityAmount}} at rate {{.RuleRate}} (effective {{.RuleEffectiveFrom.Format "2006-01-02"}})
<br>source transactions: {{range .SourceTransactions}}{{.}} {{end}}
<br>lots: {{range .LotIDs}}{{.}} {{end}}
</li>
{{end}}
</ul>
<p><a href="/">&larr; back to dashboard</a></p>
</section>`)))

// handleValuation records one 8-year deemed-disposal anniversary value:
// POST /valuations with "instrument", "date" (YYYY-MM-DD, the
// anniversary), "value" (positive decimal, per unit) and "currency"
// (ISO 4217, defaulting to EUR).
//
// This is the only way an anniversary value enters taxman. There is no
// import path and no price lookup: internal/prices serves a last price
// and is kept out of internal/engine by SPEC.md §4, and no provider
// offers the historical close an 8-year-old anniversary needs. Until a
// value is entered for a reached anniversary, that holding's tax does
// not compute at all — which is the intended behaviour, not a gap to
// paper over with an estimate.
//
// Re-submitting the same instrument and date corrects the value rather
// than adding a second one: the value of one holding on one day is a
// single fact.
func (s *Server) handleValuation(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, fmt.Sprintf("parsing form: %v", err), http.StatusBadRequest)
		return
	}

	instrument := strings.TrimSpace(r.FormValue("instrument"))
	if instrument == "" {
		http.Error(w, "valuations: instrument is required", http.StatusBadRequest)
		return
	}

	date, err := time.Parse("2006-01-02", strings.TrimSpace(r.FormValue("date")))
	if err != nil {
		http.Error(w, fmt.Sprintf("valuations: date must be YYYY-MM-DD: %v", err), http.StatusBadRequest)
		return
	}

	value, err := decimal.NewFromString(strings.TrimSpace(r.FormValue("value")))
	if err != nil {
		http.Error(w, fmt.Sprintf("valuations: value per unit must be a number: %v", err), http.StatusBadRequest)
		return
	}
	if !value.IsPositive() {
		http.Error(w, "valuations: value per unit must be positive", http.StatusBadRequest)
		return
	}

	currency := strings.ToUpper(strings.TrimSpace(r.FormValue("currency")))
	if currency == "" {
		currency = "EUR"
	}

	if err := s.valuesStore.Upsert(valuations.Valuation{
		Instrument:   instrument,
		Date:         date.UTC(),
		ValuePerUnit: value,
		Currency:     currency,
	}); err != nil {
		http.Error(w, fmt.Sprintf("valuations: %v", err), http.StatusInternalServerError)
		return
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// anniversarySchedule builds the dashboard's deemed-disposal schedule
// across every EXIT_TAX_FUND holding: each 8-year boundary reached as
// of asOf, plus the next one ahead for each lot still held, annotated
// with whether the market value it needs is on record.
//
// asOf is the same instant the liability on the page was computed at,
// so a row marked reached is one the figures above actually depend on.
// Only a reached anniversary gets a value-entry form: a value cannot be
// entered for a date that has not happened, and an upcoming boundary is
// there to be seen coming, not acted on.
//
// It deliberately does not compute tax. The whole point of the
// schedule is to be readable when the values are missing — that is
// exactly when the user needs to know which ones to go and find.
//
// A holding whose transactions can't be walked at all (an oversell) is
// skipped rather than failing the dashboard: that holding's own row
// already carries the error.
func (s *Server) anniversarySchedule(instruments []string, byInstrument map[string][]ledger.Transaction, asOf time.Time) ([]anniversaryRow, int, error) {
	var out []anniversaryRow
	needValues := 0

	for _, instrument := range instruments {
		classification, err := s.classifyStore.Classify(instrument)
		if err != nil {
			return nil, 0, fmt.Errorf("classifying %s: %w", instrument, err)
		}
		if classification != classify.ExitTaxFund {
			continue
		}

		due, err := engine.DeemedDisposalSchedule(byInstrument[instrument], asOf)
		if err != nil {
			continue
		}

		for _, d := range due {
			row := anniversaryRow{
				Instrument:  instrument,
				Description: holdingDescription(byInstrument[instrument]),
				LotAcquired: d.LotAcquired.Format("2006-01-02"),
				Date:        d.AnniversaryDate.Format("2006-01-02"),
				Quantity:    d.Quantity.String(),
				Reached:     d.Reached,
			}
			if !d.Reached {
				row.Countdown = anniversaryCountdown(d.AnniversaryDate, time.Now().UTC())
			}

			value, ok, err := s.valuesStore.Get(instrument, d.AnniversaryDate)
			if err != nil {
				return nil, 0, fmt.Errorf("looking up the value for %s on %s: %w", instrument, row.Date, err)
			}
			if ok {
				row.HaveValue = true
				row.ValuePerUnit = value.ValuePerUnit.String()
				row.Currency = value.Currency
			} else if d.Reached {
				needValues++
			}

			out = append(out, row)
		}
	}

	// Reached-but-unvalued first (they block computation), then the
	// rest in date order.
	sort.SliceStable(out, func(i, j int) bool {
		iBlocking := out[i].Reached && !out[i].HaveValue
		jBlocking := out[j].Reached && !out[j].HaveValue
		if iBlocking != jBlocking {
			return iBlocking
		}
		return out[i].Date < out[j].Date
	})

	return out, needValues, nil
}

// anniversaryCountdown says how far off an upcoming anniversary is, in
// whole calendar days from today: "tomorrow" or "in N days". Today or
// earlier is "" — that row is reached, and its status says so.
func anniversaryCountdown(date, today time.Time) string {
	d := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, time.UTC)
	t := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)
	days := int(d.Sub(t).Hours() / 24)
	switch {
	case days <= 0:
		return ""
	case days == 1:
		return "tomorrow"
	default:
		return fmt.Sprintf("in %d days", days)
	}
}
