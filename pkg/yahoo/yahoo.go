// Package yahoo provides a client for fetching quotes from Yahoo Finance.
package yahoo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hackmajoris/go-finance/pkg/justetf"
	"github.com/hackmajoris/go-finance/pkg/xetra"
)

var (
	// ErrTickerNotFound is returned when the requested symbol has no results on Yahoo Finance.
	ErrTickerNotFound = errors.New("ticker not found")
	// ErrAPIError is returned when Yahoo Finance responds with a non-200 status or an API-level error.
	ErrAPIError = errors.New("yahoo finance api error")
	// ErrNoData is returned when Yahoo Finance has no data for the requested period (e.g. future dates or delisted symbols).
	ErrNoData = errors.New("no data available for the requested period")
)

const (
	defaultBaseURL   = "https://query2.finance.yahoo.com"
	defaultV8BaseURL = "https://query1.finance.yahoo.com"
	crumbURL         = "https://query2.finance.yahoo.com/v1/test/getcrumb"
	financeURL       = "https://finance.yahoo.com/"
	userAgent        = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"
)

var reCRSF = regexp.MustCompile(`csrfToken" value="([^"]+)"`)
var reForexPair = regexp.MustCompile(`^([A-Z]{3})-([A-Z]{3})$`)

// Option is a functional option for configuring a Client.
type Option func(*Client)

// Client fetches real-time and historical quotes from Yahoo Finance.
// Use New to create a Client; it handles the session cookie and crumb
// handshake required by the Yahoo Finance API automatically.
type Client struct {
	httpClient *http.Client
	baseURL    string
	v8BaseURL  string
	crumbURL   string
	crumbMu    sync.Mutex
	crumb      string
	justETF    *justetf.Client
}

// Quote holds the current price data returned for a single symbol.
type Quote struct {
	Symbol    string  `json:"symbol"`    // Yahoo Finance ticker (e.g. "AAPL", "BTC-USD", "USD-EUR")
	Price     float64 `json:"price"`     // Regular market price
	Currency  string  `json:"currency"`  // ISO 4217 currency code (e.g. "USD", "EUR")
	QuoteType string  `json:"quoteType"` // Yahoo instrument type (e.g. "EQUITY", "ETF")
	Name      string  `json:"name"`      // Instrument name (Yahoo longName, falling back to shortName); empty when Yahoo has neither

	// Bid/ask snapshot. Outside trading hours these are the last quotes before close
	// (see MarketState). Spread and SpreadPct are 0 when either side is missing or crossed.
	Bid         float64 `json:"bid"`
	Ask         float64 `json:"ask"`
	Spread      float64 `json:"spread"`      // Ask - Bid, in Currency
	SpreadPct   float64 `json:"spreadPct"`   // Spread as a percentage of the bid/ask midpoint (0.012 = 0.012%)
	MarketState string  `json:"marketState"` // Yahoo session state: "REGULAR" while trading, otherwise e.g. "PRE", "POST", "CLOSED"
}

// newQuoteSpread computes the absolute and percentage bid/ask spread, returning zeros
// when either side is missing or the book is crossed (ask below bid).
func newQuoteSpread(bid, ask float64) (spread, pct float64) {
	if bid <= 0 || ask <= 0 || ask < bid {
		return 0, 0
	}
	spread = ask - bid
	return spread, spread / ((ask + bid) / 2) * 100
}

// HistoricalBar holds OHLC price data for a single calendar month.
// Avg is the simple average of Open, High, Low, and Close.
type HistoricalBar struct {
	Symbol string  `json:"symbol"` // Yahoo Finance ticker
	Year   int     `json:"year"`   // Calendar year (e.g. 2024)
	Month  int     `json:"month"`  // Calendar month (1–12)
	Open   float64 `json:"open"`
	High   float64 `json:"high"`
	Low    float64 `json:"low"`
	Close  float64 `json:"close"`
	Avg    float64 `json:"avg"` // (Open + High + Low + Close) / 4
}

// YearlyBar holds OHLC price data aggregated across a full calendar year.
// Open is the first monthly open, Close the last monthly close, High and Low the extremes across all months.
// Avg is the simple average of Open, High, Low, and Close.
type YearlyBar struct {
	Symbol string  `json:"symbol"` // Yahoo Finance ticker
	Year   int     `json:"year"`   // Calendar year (e.g. 2024)
	Open   float64 `json:"open"`
	High   float64 `json:"high"`
	Low    float64 `json:"low"`
	Close  float64 `json:"close"`
	Avg    float64 `json:"avg"` // (Open + High + Low + Close) / 4
}

// New creates a Client with a cookie jar and optional overrides.
func New(opts ...Option) (*Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, fmt.Errorf("creating cookie jar: %w", err)
	}
	jc, err := justetf.New()
	if err != nil {
		return nil, fmt.Errorf("creating justETF client: %w", err)
	}
	c := &Client{
		justETF:    jc,
		httpClient: &http.Client{Jar: jar},
		baseURL:    defaultBaseURL,
		v8BaseURL:  defaultV8BaseURL,
		crumbURL:   crumbURL,
	}
	for _, o := range opts {
		o(c)
	}
	return c, nil
}

// WithHTTPClient overrides the default HTTP client.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) { c.httpClient = hc }
}

// WithBaseURL overrides the Yahoo Finance API base URL.
func WithBaseURL(u string) Option {
	return func(c *Client) { c.baseURL = u }
}

// WithCrumbURL overrides the crumb endpoint URL.
func WithCrumbURL(u string) Option {
	return func(c *Client) { c.crumbURL = u }
}

// WithV8BaseURL overrides the Yahoo Finance v8 chart endpoint base URL (useful for testing).
func WithV8BaseURL(u string) Option {
	return func(c *Client) { c.v8BaseURL = u }
}

// WithJustETF overrides the justETF client used as the TER fallback in GetExpenseRatio.
func WithJustETF(jc *justetf.Client) Option {
	return func(c *Client) { c.justETF = jc }
}

// WithCrumb injects a pre-fetched crumb, skipping the consent flow.
func WithCrumb(crumb string) Option {
	return func(c *Client) { c.crumb = crumb }
}

func (c *Client) get(ctx context.Context, rawURL string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.5")
	return c.httpClient.Do(req)
}

// ensureCrumb runs the crumb handshake once, even under concurrent callers.
// A failed handshake leaves the crumb empty so the next call retries it.
// Once set, the crumb is never written again, so callers may read c.crumb
// without the lock after ensureCrumb returns.
func (c *Client) ensureCrumb(ctx context.Context) error {
	c.crumbMu.Lock()
	defer c.crumbMu.Unlock()
	if c.crumb != "" {
		return nil
	}
	return c.fetchCrumb(ctx)
}

// fetchCrumb handles the Yahoo Finance consent flow and then retrieves the crumb.
func (c *Client) fetchCrumb(ctx context.Context) error {
	// Step 1: visit Yahoo Finance; may redirect to consent.yahoo.com
	resp, err := c.get(ctx, financeURL)
	if err != nil {
		return fmt.Errorf("warming session: %w", err)
	}
	finalURL := resp.Request.URL.String()
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	// Step 2: if we landed on the consent page, accept it
	if strings.Contains(finalURL, "consent.yahoo.com") {
		if err := c.acceptConsent(ctx, finalURL, string(body)); err != nil {
			return err
		}
	}

	// Step 3: fetch the crumb
	return c.doFetchCrumb(ctx)
}

func (c *Client) acceptConsent(ctx context.Context, consentPageURL, html string) error {
	matches := reCRSF.FindStringSubmatch(html)
	if len(matches) < 2 {
		// Page may not require consent (e.g. mock) — skip silently
		return nil
	}
	csrfToken := matches[1]

	u, err := url.Parse(consentPageURL)
	if err != nil {
		return fmt.Errorf("parsing consent URL: %w", err)
	}
	sessionID := u.Query().Get("sessionId")

	form := url.Values{}
	form.Set("csrfToken", csrfToken)
	form.Set("sessionId", sessionID)
	form.Set("originalDoneUrl", financeURL)
	form.Set("namespace", "yahoo")
	form.Add("agree", "agree")
	form.Add("agree", "agree")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, consentPageURL, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("building consent POST: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Referer", consentPageURL)

	postResp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("posting consent: %w", err)
	}
	_ = postResp.Body.Close()
	return nil
}

func (c *Client) doFetchCrumb(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.crumbURL, nil)
	if err != nil {
		return fmt.Errorf("building crumb request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetching crumb: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: crumb status %d", ErrAPIError, resp.StatusCode)
	}

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("reading crumb: %w", err)
	}
	c.crumb = strings.TrimSpace(string(b))
	return nil
}

// GetQuote returns the current price for a ticker. Forex pairs like "USD-EUR" are resolved automatically.
func (c *Client) GetQuote(ctx context.Context, ticker string) (*Quote, error) {
	if err := c.ensureCrumb(ctx); err != nil {
		return nil, err
	}

	quote, err := c.doGetQuote(ctx, ticker)
	if err != nil {
		return nil, err
	}

	// Yahoo can return a result with price 0 for unrecognized symbols.
	// Fiat forex pairs (e.g. "RON-USD", "USD-EUR") need the "XXXYYY=X" format.
	if (quote == nil || quote.Price == 0) && reForexPair.MatchString(ticker) {
		m := reForexPair.FindStringSubmatch(ticker)
		quote, err = c.doGetQuote(ctx, m[1]+m[2]+"=X")
		if err != nil {
			return nil, err
		}
	}

	if quote == nil || quote.Price == 0 {
		return nil, fmt.Errorf("%w: %s", ErrTickerNotFound, ticker)
	}

	quote.Symbol = ticker
	return quote, nil
}

type v7QuoteResult struct {
	Symbol               string  `json:"symbol"`
	RegularMarketPrice   float64 `json:"regularMarketPrice"`
	Currency             string  `json:"currency"`
	QuoteType            string  `json:"quoteType"`
	LongName             string  `json:"longName"`
	ShortName            string  `json:"shortName"`
	Bid                  float64 `json:"bid"`
	Ask                  float64 `json:"ask"`
	MarketState          string  `json:"marketState"`
	TrailingPE           float64 `json:"trailingPE"`
	ForwardPE            float64 `json:"forwardPE"`
	AverageAnalystRating string  `json:"averageAnalystRating"`
}

// fetchV7Quote fetches the raw v7 quote result for a symbol (requires crumb).
func (c *Client) fetchV7Quote(ctx context.Context, symbol string) (*v7QuoteResult, error) {
	u, err := url.Parse(fmt.Sprintf("%s/v7/finance/quote", c.baseURL))
	if err != nil {
		return nil, fmt.Errorf("parsing url: %w", err)
	}
	q := u.Query()
	q.Set("symbols", symbol)
	q.Set("crumb", c.crumb)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("executing request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: status %d", ErrAPIError, resp.StatusCode)
	}

	var payload struct {
		QuoteResponse struct {
			Result []v7QuoteResult `json:"result"`
			Error  interface{}     `json:"error"`
		} `json:"quoteResponse"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}

	if payload.QuoteResponse.Error != nil {
		return nil, fmt.Errorf("%w: %v", ErrAPIError, payload.QuoteResponse.Error)
	}

	if len(payload.QuoteResponse.Result) == 0 {
		return nil, nil
	}

	r := payload.QuoteResponse.Result[0]
	return &r, nil
}

func (c *Client) doGetQuote(ctx context.Context, symbol string) (*Quote, error) {
	r, err := c.fetchV7Quote(ctx, symbol)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, nil
	}
	spread, pct := newQuoteSpread(r.Bid, r.Ask)
	name := r.LongName
	if name == "" {
		name = r.ShortName
	}
	return &Quote{
		Symbol:      r.Symbol,
		Price:       r.RegularMarketPrice,
		Currency:    r.Currency,
		QuoteType:   r.QuoteType,
		Name:        name,
		Bid:         r.Bid,
		Ask:         r.Ask,
		Spread:      spread,
		SpreadPct:   pct,
		MarketState: r.MarketState,
	}, nil
}

// PERatio holds the trailing and forward P/E ratios for a symbol.
// ForwardPE is 0 when Yahoo has no analyst earnings estimate for the stock.
type PERatio struct {
	Symbol         string  `json:"symbol"`         // Yahoo Finance ticker
	PE             float64 `json:"pe"`             // trailing twelve-month price/earnings ratio
	ForwardPE      float64 `json:"forwardPE"`      // price / next fiscal year's estimated earnings
	Interpretation string  `json:"interpretation"` // plain-language read of the ratio; compare against sector peers, not in isolation
}

// describePE explains what the trailing/forward P/E combination signals.
func describePE(pe, forwardPE float64) string {
	switch {
	case pe == 0:
		return "No trailing P/E (company has no positive trailing earnings). Forward P/E, if present, reflects analyst earnings estimates instead."
	case forwardPE == 0:
		return "No forward P/E (no analyst earnings estimate). Trailing P/E only — compare against sector peers to judge if the stock is cheap or expensive."
	case forwardPE < pe:
		return "Forward P/E below trailing P/E: earnings expected to grow, market pricing in improvement."
	case forwardPE > pe:
		return "Forward P/E above trailing P/E: earnings expected to shrink, or current earnings include a one-off boost."
	default:
		return "Forward P/E roughly equals trailing P/E: earnings expected to stay flat."
	}
}

// GetPE returns the trailing and forward P/E ratios for a stock ticker.
func (c *Client) GetPE(ctx context.Context, ticker string) (*PERatio, error) {
	if err := c.ensureCrumb(ctx); err != nil {
		return nil, err
	}

	r, err := c.fetchV7Quote(ctx, ticker)
	if err != nil {
		return nil, err
	}

	if r == nil || (r.TrailingPE == 0 && r.ForwardPE == 0) {
		return nil, fmt.Errorf("%w: %s", ErrTickerNotFound, ticker)
	}

	return &PERatio{
		Symbol:         ticker,
		PE:             r.TrailingPE,
		ForwardPE:      r.ForwardPE,
		Interpretation: describePE(r.TrailingPE, r.ForwardPE),
	}, nil
}

// AnalystRating holds Yahoo's average analyst recommendation for a symbol.
// Score runs 1 (Strong Buy) to 5 (Sell); Rating is the plain-English label
// Yahoo derives from it (e.g. "Buy").
type AnalystRating struct {
	Symbol string  `json:"symbol"` // Yahoo Finance ticker
	Score  float64 `json:"score"`  // 1 (Strong Buy) – 5 (Sell)
	Rating string  `json:"rating"` // e.g. "Buy"
}

// GetAnalystRating returns Yahoo's average analyst recommendation for a stock ticker.
func (c *Client) GetAnalystRating(ctx context.Context, ticker string) (*AnalystRating, error) {
	if err := c.ensureCrumb(ctx); err != nil {
		return nil, err
	}

	r, err := c.fetchV7Quote(ctx, ticker)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, fmt.Errorf("%w: %s", ErrTickerNotFound, ticker)
	}

	// Empty AverageAnalystRating means the ticker exists but has no analyst
	// coverage (common for small caps and foreign listings) — not an error.
	score, rating := parseAnalystRating(r.AverageAnalystRating)
	return &AnalystRating{Symbol: ticker, Score: score, Rating: rating}, nil
}

// parseAnalystRating splits Yahoo's "2.2 - Buy" format into its numeric score and label.
func parseAnalystRating(s string) (float64, string) {
	score, rating, found := strings.Cut(s, " - ")
	if !found {
		return 0, s
	}
	f, _ := strconv.ParseFloat(score, 64)
	return f, rating
}

// FreeCashFlow holds the trailing twelve-month free cash flow for a symbol.
type FreeCashFlow struct {
	Symbol         string  `json:"symbol"`         // Yahoo Finance ticker
	FCF            float64 `json:"fcf"`            // trailing twelve-month free cash flow, in the reporting currency
	Interpretation string  `json:"interpretation"` // plain-language read of the value
}

// describeFCF explains what the free cash flow sign signals.
func describeFCF(fcf float64) string {
	switch {
	case fcf > 0:
		return "Positive free cash flow: the business generates more cash than it spends on operations and capex, self-funding without relying on debt or share issuance."
	case fcf < 0:
		return "Negative free cash flow: the business is burning cash on operations/capex. Normal for early-growth or heavy-capex phases, a warning sign if sustained without a credible path to positive FCF."
	default:
		return "Zero free cash flow: operating cash flow exactly offset by capital expenditure."
	}
}

// GetFreeCashFlow returns the trailing twelve-month free cash flow for a stock ticker.
func (c *Client) GetFreeCashFlow(ctx context.Context, ticker string) (*FreeCashFlow, error) {
	m, err := c.fetchModules(ctx, ticker, "financialData")
	if err != nil {
		return nil, err
	}
	return m.freeCashFlow(ticker), nil
}

// CashFlowQuality holds operating cash flow against net income for a symbol.
// Ratio near 1 signals earnings backed by cash. Well below 1 (or negative) signals
// earnings inflated by non-cash items (accruals, one-off gains) — a quality warning.
// Well above 1 usually means net income was suppressed by non-cash charges (D&A,
// impairments) rather than "extra good" — investigate rather than read as bullish.
// The ratio is unstable whenever NetIncome sits near zero, since any OCF then
// produces an extreme value regardless of how normal cash generation actually is.
type CashFlowQuality struct {
	Symbol            string  `json:"symbol"`            // Yahoo Finance ticker
	OperatingCashFlow float64 `json:"operatingCashFlow"` // trailing twelve-month cash from operations
	NetIncome         float64 `json:"netIncome"`         // trailing twelve-month net income
	Ratio             float64 `json:"ratio"`             // OperatingCashFlow / NetIncome; 0 when NetIncome is 0
	Interpretation    string  `json:"interpretation"`    // plain-language read of the ratio
}

// describeCashFlowQuality explains what the OCF/NetIncome ratio signals.
func describeCashFlowQuality(ratio, netIncome float64) string {
	switch {
	case netIncome == 0:
		return "Net income is zero: ratio undefined, cannot assess earnings quality this way."
	case ratio >= 0.8 && ratio <= 1.3:
		return "Ratio close to 1: earnings are roughly cash-backed, a healthy sign."
	case ratio < 0.8 && ratio >= 0:
		return "Ratio well below 1: earnings not fully backed by cash — possible accruals or aggressive revenue recognition inflating net income. Worth investigating."
	case ratio < 0:
		return "Negative ratio: operating cash flow and net income have opposite signs. Worth investigating which one is the outlier and why."
	default:
		return "Ratio well above 1: net income likely suppressed by non-cash charges (depreciation, impairments, write-downs) rather than a sign of extra strength. Also unstable when net income is near zero — check the absolute net income figure before drawing conclusions."
	}
}

// GetOperatingCashFlowVsNetIncome returns trailing twelve-month operating cash flow
// against net income for a stock ticker.
func (c *Client) GetOperatingCashFlowVsNetIncome(ctx context.Context, ticker string) (*CashFlowQuality, error) {
	m, err := c.fetchModules(ctx, ticker, "financialData,defaultKeyStatistics")
	if err != nil {
		return nil, err
	}
	return m.cashFlowQuality(ticker), nil
}

// DebtToEquity holds the debt-to-equity ratio for a symbol.
// Yahoo reports it as a percentage (e.g. 150.5 means total debt is 1.5x total equity).
type DebtToEquity struct {
	Symbol         string  `json:"symbol"`         // Yahoo Finance ticker
	Ratio          float64 `json:"ratio"`          // total debt / total equity, as a percentage
	Interpretation string  `json:"interpretation"` // plain-language read of the ratio; compare against sector peers, not an absolute threshold
}

// describeDebtToEquity explains what the debt-to-equity percentage signals.
func describeDebtToEquity(ratio float64) string {
	switch {
	case ratio == 0:
		return "No reported debt relative to equity — a net-cash or debt-free balance sheet. Not automatically a strength; may just mean the company doesn't use leverage."
	case ratio < 100:
		return "Equity funds more of the business than debt. Generally lower interest-rate and refinancing risk, but compare against sector peers — capital-heavy industries (shipping, REITs, utilities) run naturally higher leverage than this and it's still normal for them."
	default:
		return "Debt exceeds equity. Higher leverage means higher interest burden and higher risk in a downturn, but common and often healthy in capital-heavy or asset-backed industries (shipping, REITs, utilities). Read against sector peers and pair with cash flow strength, not in isolation."
	}
}

// GetDebtToEquity returns the debt-to-equity ratio for a stock ticker.
func (c *Client) GetDebtToEquity(ctx context.Context, ticker string) (*DebtToEquity, error) {
	m, err := c.fetchModules(ctx, ticker, "financialData")
	if err != nil {
		return nil, err
	}
	return m.debtToEquity(ticker), nil
}

// EVToEBITDA holds the enterprise-value-to-EBITDA ratio for a symbol.
// Unlike P/E, it's capital-structure neutral (accounts for debt and cash),
// which makes it more comparable across companies with different leverage.
type EVToEBITDA struct {
	Symbol         string  `json:"symbol"`         // Yahoo Finance ticker
	Ratio          float64 `json:"ratio"`          // enterprise value / trailing twelve-month EBITDA
	Interpretation string  `json:"interpretation"` // plain-language read of the ratio; compare against sector peers, not an absolute threshold
}

// describeEVToEBITDA explains what the EV/EBITDA ratio signals.
func describeEVToEBITDA(ratio float64) string {
	switch {
	case ratio < 0:
		return "Negative ratio: EBITDA is negative, the business isn't generating positive operating earnings. Common for early-stage or distressed companies — treat as a warning, not a bargain."
	case ratio == 0:
		return "Ratio is zero or unavailable — Yahoo has no enterprise value or EBITDA figure for this symbol."
	case ratio < 10:
		return "Below 10x: cheap relative to operating earnings by common rule-of-thumb standards, but compare against sector peers — capital-light or high-growth sectors often trade structurally higher."
	case ratio <= 15:
		return "Roughly 10x–15x: in the typical range for a stable, moderately valued business. Compare against sector peers for context."
	default:
		return "Above 15x: expensive relative to operating earnings — market is pricing in strong growth, or EBITDA is temporarily depressed. Compare against sector peers before reading as overvalued."
	}
}

// GetEVToEBITDA returns the enterprise-value-to-EBITDA ratio for a stock ticker.
func (c *Client) GetEVToEBITDA(ctx context.Context, ticker string) (*EVToEBITDA, error) {
	m, err := c.fetchModules(ctx, ticker, "defaultKeyStatistics")
	if err != nil {
		return nil, err
	}
	return m.evToEBITDA(ticker), nil
}

// rawValue matches Yahoo's {"raw": <number>, "fmt": ...} field wrapper; only Raw is read.
type rawValue struct {
	Raw float64 `json:"raw"`
}

// fetchQuoteSummary fetches the given quoteSummary modules for a symbol and decodes the
// first result into out (requires crumb). It returns false, nil (leaving out untouched)
// when Yahoo has no data for the symbol (404 or empty result), so callers can map that to
// ErrTickerNotFound while keeping it distinct from transport/API errors.
func (c *Client) fetchQuoteSummary(ctx context.Context, symbol, modules string, out interface{}) (bool, error) {
	u, err := url.Parse(fmt.Sprintf("%s/v10/finance/quoteSummary/%s", c.baseURL, symbol))
	if err != nil {
		return false, fmt.Errorf("parsing url: %w", err)
	}
	q := u.Query()
	q.Set("modules", modules)
	q.Set("crumb", c.crumb)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false, fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("executing request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("%w: status %d", ErrAPIError, resp.StatusCode)
	}

	var payload struct {
		QuoteSummary struct {
			Result []json.RawMessage `json:"result"`
			Error  interface{}       `json:"error"`
		} `json:"quoteSummary"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return false, fmt.Errorf("decoding response: %w", err)
	}
	if payload.QuoteSummary.Error != nil {
		return false, fmt.Errorf("%w: %v", ErrAPIError, payload.QuoteSummary.Error)
	}
	if len(payload.QuoteSummary.Result) == 0 {
		return false, nil
	}
	if err := json.Unmarshal(payload.QuoteSummary.Result[0], out); err != nil {
		return false, fmt.Errorf("decoding result: %w", err)
	}
	return true, nil
}

// fundamentalsModules is every quoteSummary module GetFundamentals reads in one request.
const fundamentalsModules = "financialData,defaultKeyStatistics,summaryDetail,calendarEvents,assetProfile"

// quoteSummaryModules is the union of quoteSummary fields read by the single-indicator
// methods and GetFundamentals. Each method requests only the modules it needs; fields of
// modules not requested decode to zero. Both paths share the builder methods below, so a
// batched and a single-indicator read of the same data always agree.
type quoteSummaryModules struct {
	FinancialData struct {
		FreeCashflow      rawValue `json:"freeCashflow"`
		OperatingCashflow rawValue `json:"operatingCashflow"`
		DebtToEquity      rawValue `json:"debtToEquity"`
		ProfitMargins     rawValue `json:"profitMargins"`
		OperatingMargins  rawValue `json:"operatingMargins"`
		RevenueGrowth     rawValue `json:"revenueGrowth"`
		TotalCash         rawValue `json:"totalCash"`
		TotalDebt         rawValue `json:"totalDebt"`
		FinancialCurrency string   `json:"financialCurrency"`
	} `json:"financialData"`
	DefaultKeyStatistics struct {
		NetIncomeToCommon        rawValue `json:"netIncomeToCommon"`
		EnterpriseToEbitda       rawValue `json:"enterpriseToEbitda"`
		PriceToBook              rawValue `json:"priceToBook"`
		EarningsQuarterlyGrowth  rawValue `json:"earningsQuarterlyGrowth"`
		AnnualReportExpenseRatio rawValue `json:"annualReportExpenseRatio"`
	} `json:"defaultKeyStatistics"`
	SummaryDetail struct {
		MarketCap     rawValue `json:"marketCap"`
		PriceToSales  rawValue `json:"priceToSalesTrailing12Months"`
		DividendYield rawValue `json:"dividendYield"`
		PayoutRatio   rawValue `json:"payoutRatio"`
	} `json:"summaryDetail"`
	CalendarEvents struct {
		DividendDate rawValue `json:"dividendDate"`
	} `json:"calendarEvents"`
	AssetProfile struct {
		Sector string `json:"sector"`
	} `json:"assetProfile"`
	FundProfile struct {
		FeesExpensesInvestment struct {
			AnnualReportExpenseRatio rawValue `json:"annualReportExpenseRatio"`
		} `json:"feesExpensesInvestment"`
	} `json:"fundProfile"`
	TopHoldings struct {
		Holdings []struct {
			Symbol         string   `json:"symbol"`
			HoldingName    string   `json:"holdingName"`
			HoldingPercent rawValue `json:"holdingPercent"`
		} `json:"holdings"`
	} `json:"topHoldings"`
}

// fetchModules ensures a crumb, fetches the given quoteSummary modules for ticker, and maps
// a missing symbol to ErrTickerNotFound.
func (c *Client) fetchModules(ctx context.Context, ticker, modules string) (*quoteSummaryModules, error) {
	if err := c.ensureCrumb(ctx); err != nil {
		return nil, err
	}
	var m quoteSummaryModules
	found, err := c.fetchQuoteSummary(ctx, ticker, modules, &m)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w: %s", ErrTickerNotFound, ticker)
	}
	return &m, nil
}

func (m *quoteSummaryModules) freeCashFlow(ticker string) *FreeCashFlow {
	v := m.FinancialData.FreeCashflow.Raw
	return &FreeCashFlow{Symbol: ticker, FCF: v, Interpretation: describeFCF(v)}
}

func (m *quoteSummaryModules) cashFlowQuality(ticker string) *CashFlowQuality {
	q := &CashFlowQuality{
		Symbol:            ticker,
		OperatingCashFlow: m.FinancialData.OperatingCashflow.Raw,
		NetIncome:         m.DefaultKeyStatistics.NetIncomeToCommon.Raw,
	}
	if q.NetIncome != 0 {
		q.Ratio = q.OperatingCashFlow / q.NetIncome
	}
	q.Interpretation = describeCashFlowQuality(q.Ratio, q.NetIncome)
	return q
}

func (m *quoteSummaryModules) debtToEquity(ticker string) *DebtToEquity {
	v := m.FinancialData.DebtToEquity.Raw
	return &DebtToEquity{Symbol: ticker, Ratio: v, Interpretation: describeDebtToEquity(v)}
}

func (m *quoteSummaryModules) evToEBITDA(ticker string) *EVToEBITDA {
	v := m.DefaultKeyStatistics.EnterpriseToEbitda.Raw
	return &EVToEBITDA{Symbol: ticker, Ratio: v, Interpretation: describeEVToEBITDA(v)}
}

func (m *quoteSummaryModules) marketCap(ticker string) *MarketCap {
	v := m.SummaryDetail.MarketCap.Raw
	return &MarketCap{Symbol: ticker, MarketCap: v, Interpretation: describeMarketCap(v)}
}

func (m *quoteSummaryModules) priceToSales(ticker string) *PriceToSales {
	v := m.SummaryDetail.PriceToSales.Raw
	return &PriceToSales{Symbol: ticker, Ratio: v, Interpretation: describePriceToSales(v)}
}

func (m *quoteSummaryModules) sector(ticker string) *Sector {
	return &Sector{Symbol: ticker, Sector: m.AssetProfile.Sector}
}

func (m *quoteSummaryModules) priceToBook(ticker string) *PriceToBook {
	v := m.DefaultKeyStatistics.PriceToBook.Raw
	return &PriceToBook{Symbol: ticker, Ratio: v, Interpretation: describePriceToBook(v)}
}

func (m *quoteSummaryModules) freeCashFlowYield(ticker string) *FreeCashFlowYield {
	fcf := m.FinancialData.FreeCashflow.Raw
	mc := m.SummaryDetail.MarketCap.Raw
	yield := 0.0
	if mc != 0 {
		yield = fcf / mc * 100
	}
	return &FreeCashFlowYield{Symbol: ticker, FCF: fcf, MarketCap: mc, Yield: yield, Interpretation: describeFreeCashFlowYield(yield, mc)}
}

func (m *quoteSummaryModules) profitMargin(ticker string) *ProfitMargin {
	pct := m.FinancialData.ProfitMargins.Raw * 100
	return &ProfitMargin{Symbol: ticker, Margin: pct, Interpretation: describeProfitMargin(pct)}
}

func (m *quoteSummaryModules) operatingMargin(ticker string) *OperatingMargin {
	pct := m.FinancialData.OperatingMargins.Raw * 100
	return &OperatingMargin{Symbol: ticker, Margin: pct, Interpretation: describeOperatingMargin(pct)}
}

func (m *quoteSummaryModules) quarterlyEarningsGrowth(ticker string) *QuarterlyEarningsGrowth {
	pct := m.DefaultKeyStatistics.EarningsQuarterlyGrowth.Raw * 100
	return &QuarterlyEarningsGrowth{Symbol: ticker, Growth: pct, Interpretation: describeYoYGrowth(pct, "Quarterly earnings")}
}

func (m *quoteSummaryModules) quarterlyRevenueGrowth(ticker string) *QuarterlyRevenueGrowth {
	pct := m.FinancialData.RevenueGrowth.Raw * 100
	return &QuarterlyRevenueGrowth{Symbol: ticker, Growth: pct, Interpretation: describeYoYGrowth(pct, "Quarterly revenue")}
}

func (m *quoteSummaryModules) cash(ticker string) *Cash {
	return &Cash{Symbol: ticker, Cash: m.FinancialData.TotalCash.Raw, Interpretation: "Total cash and short-term investments on the balance sheet. Pair with Debt for the net position."}
}

func (m *quoteSummaryModules) debt(ticker string) *Debt {
	return &Debt{Symbol: ticker, Debt: m.FinancialData.TotalDebt.Raw, Interpretation: "Total short- and long-term borrowings on the balance sheet. Pair with Cash for the net position and read against cash flow strength."}
}

func (m *quoteSummaryModules) dividendYield(ticker string) *DividendYield {
	pct := m.SummaryDetail.DividendYield.Raw * 100
	return &DividendYield{Symbol: ticker, Yield: pct, Interpretation: describeDividendYield(pct)}
}

func (m *quoteSummaryModules) payoutRatio(ticker string) *PayoutRatio {
	pct := m.SummaryDetail.PayoutRatio.Raw * 100
	return &PayoutRatio{Symbol: ticker, Ratio: pct, Interpretation: describePayoutRatio(pct)}
}

func (m *quoteSummaryModules) payoutDate(ticker string) *PayoutDate {
	var d time.Time
	if raw := m.CalendarEvents.DividendDate.Raw; raw > 0 {
		d = time.Unix(int64(raw), 0).UTC()
	}
	return &PayoutDate{Symbol: ticker, Date: d, Interpretation: describePayoutDate(d)}
}

func (m *quoteSummaryModules) expenseRatio(ticker string) *ExpenseRatio {
	v := m.FundProfile.FeesExpensesInvestment.AnnualReportExpenseRatio.Raw
	if v == 0 {
		v = m.DefaultKeyStatistics.AnnualReportExpenseRatio.Raw
	}
	pct := v * 100
	r := &ExpenseRatio{Symbol: ticker, TER: pct, Interpretation: describeExpenseRatio(pct)}
	if pct != 0 {
		r.Source = "Yahoo"
	}
	return r
}

func (m *quoteSummaryModules) topHoldings(ticker string) *TopHoldings {
	t := &TopHoldings{Symbol: ticker, Holdings: []Holding{}}
	for _, h := range m.TopHoldings.Holdings {
		t.Holdings = append(t.Holdings, Holding{Symbol: h.Symbol, Name: h.HoldingName, Weight: h.HoldingPercent.Raw * 100})
	}
	return t
}

// Fundamentals bundles every quoteSummary-based indicator for one symbol, fetched in a
// single request. Each field equals what the matching single-indicator method returns.
type Fundamentals struct {
	Symbol                  string                   `json:"symbol"`
	Currency                string                   `json:"currency"` // ISO 4217 code the financial statements are reported in; empty when Yahoo has none (e.g. ETFs)
	Sector                  *Sector                  `json:"sector"`
	FreeCashFlow            *FreeCashFlow            `json:"freeCashFlow"`
	CashFlowQuality         *CashFlowQuality         `json:"cashFlowQuality"`
	DebtToEquity            *DebtToEquity            `json:"debtToEquity"`
	EVToEBITDA              *EVToEBITDA              `json:"evToEBITDA"`
	MarketCap               *MarketCap               `json:"marketCap"`
	PriceToSales            *PriceToSales            `json:"priceToSales"`
	PriceToBook             *PriceToBook             `json:"priceToBook"`
	FreeCashFlowYield       *FreeCashFlowYield       `json:"freeCashFlowYield"`
	ProfitMargin            *ProfitMargin            `json:"profitMargin"`
	OperatingMargin         *OperatingMargin         `json:"operatingMargin"`
	QuarterlyEarningsGrowth *QuarterlyEarningsGrowth `json:"quarterlyEarningsGrowth"`
	QuarterlyRevenueGrowth  *QuarterlyRevenueGrowth  `json:"quarterlyRevenueGrowth"`
	Cash                    *Cash                    `json:"cash"`
	Debt                    *Debt                    `json:"debt"`
	DividendYield           *DividendYield           `json:"dividendYield"`
	PayoutRatio             *PayoutRatio             `json:"payoutRatio"`
	PayoutDate              *PayoutDate              `json:"payoutDate"`
}

// GetFundamentals returns every quoteSummary-based indicator for a stock ticker in one
// request, instead of one request per indicator method.
func (c *Client) GetFundamentals(ctx context.Context, ticker string) (*Fundamentals, error) {
	m, err := c.fetchModules(ctx, ticker, fundamentalsModules)
	if err != nil {
		return nil, err
	}
	return &Fundamentals{
		Symbol:                  ticker,
		Currency:                m.FinancialData.FinancialCurrency,
		Sector:                  m.sector(ticker),
		FreeCashFlow:            m.freeCashFlow(ticker),
		CashFlowQuality:         m.cashFlowQuality(ticker),
		DebtToEquity:            m.debtToEquity(ticker),
		EVToEBITDA:              m.evToEBITDA(ticker),
		MarketCap:               m.marketCap(ticker),
		PriceToSales:            m.priceToSales(ticker),
		PriceToBook:             m.priceToBook(ticker),
		FreeCashFlowYield:       m.freeCashFlowYield(ticker),
		ProfitMargin:            m.profitMargin(ticker),
		OperatingMargin:         m.operatingMargin(ticker),
		QuarterlyEarningsGrowth: m.quarterlyEarningsGrowth(ticker),
		QuarterlyRevenueGrowth:  m.quarterlyRevenueGrowth(ticker),
		Cash:                    m.cash(ticker),
		Debt:                    m.debt(ticker),
		DividendYield:           m.dividendYield(ticker),
		PayoutRatio:             m.payoutRatio(ticker),
		PayoutDate:              m.payoutDate(ticker),
	}, nil
}

// MarketCap holds the total market value of a company's outstanding shares.
type MarketCap struct {
	Symbol         string  `json:"symbol"`         // Yahoo Finance ticker
	MarketCap      float64 `json:"marketCap"`      // shares outstanding × price, in the reporting currency
	Interpretation string  `json:"interpretation"` // plain-language read of the size bucket
}

func describeMarketCap(v float64) string {
	switch {
	case v >= 2e11:
		return "Mega cap (≥$200B): among the largest, most liquid companies — typically stable but slower-growing."
	case v >= 1e10:
		return "Large cap ($10B–$200B): established company, generally lower volatility than smaller peers."
	case v >= 2e9:
		return "Mid cap ($2B–$10B): a balance of growth potential and established footing."
	case v > 0:
		return "Small cap (<$2B): higher growth potential but typically more volatile and less liquid."
	default:
		return "No market cap reported for this symbol."
	}
}

// GetMarketCap returns the market capitalization for a stock ticker.
func (c *Client) GetMarketCap(ctx context.Context, ticker string) (*MarketCap, error) {
	m, err := c.fetchModules(ctx, ticker, "summaryDetail")
	if err != nil {
		return nil, err
	}
	return m.marketCap(ticker), nil
}

// PriceToSales holds the trailing price/sales ratio for a symbol.
type PriceToSales struct {
	Symbol         string  `json:"symbol"`         // Yahoo Finance ticker
	Ratio          float64 `json:"ratio"`          // price / trailing twelve-month sales per share
	Interpretation string  `json:"interpretation"` // plain-language read; compare against sector peers
}

func describePriceToSales(r float64) string {
	switch {
	case r <= 0:
		return "No price/sales ratio reported for this symbol."
	case r < 1:
		return "Below 1x: valued at less than a year of sales — often cheap, but check why (thin margins, shrinking revenue). Compare against sector peers."
	case r <= 3:
		return "Roughly 1x–3x: a moderate sales multiple for a typical business. Read against sector peers, not in isolation."
	default:
		return "Above 3x: a premium to sales, pricing in growth or high margins. Rich for slow growers, normal for software. Compare against sector peers."
	}
}

// GetPriceToSales returns the trailing price/sales ratio for a stock ticker.
func (c *Client) GetPriceToSales(ctx context.Context, ticker string) (*PriceToSales, error) {
	m, err := c.fetchModules(ctx, ticker, "summaryDetail")
	if err != nil {
		return nil, err
	}
	return m.priceToSales(ticker), nil
}

// ExpenseRatio holds a fund's total expense ratio (TER).
type ExpenseRatio struct {
	Symbol         string  `json:"symbol"`         // Yahoo Finance ticker
	TER            float64 `json:"ter"`            // annual expense ratio as a percentage of assets (0.03 = 0.03%); 0 when no source has it
	Source         string  `json:"source"`         // where TER came from: "Yahoo", "justETF", or "" when TER is 0
	ISIN           string  `json:"isin,omitempty"` // fund ISIN; set when TER came from justETF
	Interpretation string  `json:"interpretation"` // plain-language read of the cost level
}

func describeExpenseRatio(pct float64) string {
	switch {
	case pct <= 0:
		return "No expense ratio reported."
	case pct <= 0.2:
		return "Low cost — typical of broad index funds."
	case pct <= 0.5:
		return "Moderate cost — common for regional, sector or factor funds."
	default:
		return "High cost — compare against cheaper funds tracking a similar index."
	}
}

// GetExpenseRatio returns the total expense ratio (TER) for an ETF or fund ticker.
// When Yahoo has no TER and the ticker is a Xetra listing (".DE"), the ISIN is looked
// up in the embedded Xetra ETF list and the TER is read from justETF instead.
func (c *Client) GetExpenseRatio(ctx context.Context, ticker string) (*ExpenseRatio, error) {
	m, err := c.fetchModules(ctx, ticker, "fundProfile,defaultKeyStatistics")
	if err != nil && !errors.Is(err, ErrTickerNotFound) {
		return nil, err
	}
	if err == nil {
		if r := m.expenseRatio(ticker); r.TER != 0 {
			return r, nil
		}
	}

	etf, onXetra := xetra.LookupYahoo(ticker)
	if !onXetra {
		if err != nil {
			return nil, err
		}
		return m.expenseRatio(ticker), nil
	}
	j, jerr := c.justETF.GetTER(ctx, etf.ISIN)
	switch {
	case jerr == nil:
		return &ExpenseRatio{Symbol: ticker, TER: j.TER, Source: "justETF", ISIN: etf.ISIN, Interpretation: describeExpenseRatio(j.TER)}, nil
	case errors.Is(jerr, justetf.ErrNotFound):
		if err != nil {
			return nil, err
		}
		return m.expenseRatio(ticker), nil
	default:
		return nil, fmt.Errorf("justETF fallback for %s: %w", etf.ISIN, jerr)
	}
}

// Holding is one position inside a fund.
type Holding struct {
	Symbol string  `json:"symbol"` // ticker of the held company (e.g. "NVDA")
	Name   string  `json:"name"`   // company name
	Weight float64 `json:"weight"` // share of fund assets as a percentage (8.08 = 8.08%)
}

// TopHoldings holds a fund's largest positions as reported by Yahoo (typically the top 10).
type TopHoldings struct {
	Symbol   string    `json:"symbol"`   // Yahoo Finance ticker of the fund
	Holdings []Holding `json:"holdings"` // largest first; empty when Yahoo has none
}

// GetTopHoldings returns the largest positions held by an ETF or fund ticker.
func (c *Client) GetTopHoldings(ctx context.Context, ticker string) (*TopHoldings, error) {
	m, err := c.fetchModules(ctx, ticker, "topHoldings")
	if err != nil {
		return nil, err
	}
	return m.topHoldings(ticker), nil
}

// Sector holds a company's business sector classification (e.g. "Technology").
type Sector struct {
	Symbol string `json:"symbol"` // Yahoo Finance ticker
	Sector string `json:"sector"` // Yahoo's top-level sector classification
}

// GetSector returns the business sector classification for a stock ticker.
func (c *Client) GetSector(ctx context.Context, ticker string) (*Sector, error) {
	m, err := c.fetchModules(ctx, ticker, "assetProfile")
	if err != nil {
		return nil, err
	}
	return m.sector(ticker), nil
}

// sectorPeerCount is how many of a sector's top companies (by market weight) are
// aggregated into the sector benchmark.
const sectorPeerCount = 10

// SectorBenchmark compares a stock's trailing P/E and EV/EBITDA against a
// market-cap-weighted sector aggregate — ΣmarketCap/ΣnetIncome for P/E, and
// ΣenterpriseValue/ΣEBITDA for EV/EBITDA — computed across the sector's top
// peer companies by market weight. This is a weighted average, not a
// statistical median: a handful of mega-caps dominate the sum, same as how
// Yahoo itself weights sector performance.
type SectorBenchmark struct {
	Symbol    string `json:"symbol"`    // Yahoo Finance ticker
	Sector    string `json:"sector"`    // Yahoo's top-level sector classification
	PeerCount int    `json:"peerCount"` // peers whose data was actually available and used

	PE                float64 `json:"pe"`                // this stock's trailing P/E
	SectorPE          float64 `json:"sectorPE"`          // sector aggregate P/E
	PEVsSectorPercent float64 `json:"peVsSectorPercent"` // (PE - SectorPE) / SectorPE * 100

	EVToEBITDA                float64 `json:"evToEBITDA"`                // this stock's EV/EBITDA
	SectorEVToEBITDA          float64 `json:"sectorEVToEBITDA"`          // sector aggregate EV/EBITDA
	EVToEBITDAVsSectorPercent float64 `json:"evToEBITDAVsSectorPercent"` // (EVToEBITDA - SectorEVToEBITDA) / SectorEVToEBITDA * 100
}

// GetSectorBenchmark compares a stock ticker's trailing P/E and EV/EBITDA against
// a market-cap-weighted aggregate of the top peer companies in its sector.
func (c *Client) GetSectorBenchmark(ctx context.Context, ticker string) (*SectorBenchmark, error) {
	if err := c.ensureCrumb(ctx); err != nil {
		return nil, err
	}

	// PE and EV/EBITDA don't depend on the sector, so fetch them alongside the
	// sector → peers → peer-data chain instead of before it.
	var (
		pe           *PERatio
		ev           *EVToEBITDA
		peErr, evErr error
		ratios       sync.WaitGroup
	)
	ratios.Add(2)
	go func() {
		defer ratios.Done()
		pe, peErr = c.GetPE(ctx, ticker)
	}()
	go func() {
		defer ratios.Done()
		ev, evErr = c.GetEVToEBITDA(ctx, ticker)
	}()

	sector, sectorErr := c.GetSector(ctx, ticker)
	var (
		peers    []string
		peersErr error
	)
	if sectorErr == nil {
		peers, peersErr = c.fetchSectorPeers(ctx, sectorSlug(sector.Sector), sectorPeerCount)
	}

	var (
		mu                            sync.Mutex
		sumMarketCap, sumNetIncome    float64
		sumEnterpriseValue, sumEBITDA float64
		peerCount                     int
		wg                            sync.WaitGroup
	)
	for _, peer := range peers {
		wg.Add(1)
		go func(symbol string) {
			defer wg.Done()
			in, found, err := c.fetchValuationAggregateInputs(ctx, symbol)
			if err != nil || !found || !in.sane() {
				return
			}
			mu.Lock()
			sumMarketCap += in.marketCap
			sumNetIncome += in.netIncome
			sumEnterpriseValue += in.enterpriseValue
			sumEBITDA += in.ebitda
			peerCount++
			mu.Unlock()
		}(peer)
	}
	wg.Wait()
	ratios.Wait()

	for _, err := range []error{sectorErr, peErr, evErr, peersErr} {
		if err != nil {
			return nil, err
		}
	}
	if peerCount == 0 {
		return nil, fmt.Errorf("%w: no sector peer data available for sector %q", ErrAPIError, sector.Sector)
	}

	b := &SectorBenchmark{
		Symbol:     ticker,
		Sector:     sector.Sector,
		PeerCount:  peerCount,
		PE:         pe.PE,
		EVToEBITDA: ev.Ratio,
	}
	if sumNetIncome != 0 {
		b.SectorPE = sumMarketCap / sumNetIncome
	}
	if sumEBITDA != 0 {
		b.SectorEVToEBITDA = sumEnterpriseValue / sumEBITDA
	}
	if b.SectorPE != 0 {
		b.PEVsSectorPercent = (b.PE - b.SectorPE) / b.SectorPE * 100
	}
	if b.SectorEVToEBITDA != 0 {
		b.EVToEBITDAVsSectorPercent = (b.EVToEBITDA - b.SectorEVToEBITDA) / b.SectorEVToEBITDA * 100
	}
	return b, nil
}

// sectorSlug converts a Yahoo sector name (e.g. "Financial Services") into the
// slug used by Yahoo's sectors endpoint (e.g. "financial-services").
func sectorSlug(sector string) string {
	return strings.ToLower(strings.ReplaceAll(sector, " ", "-"))
}

// fetchSectorPeers returns up to n ticker symbols from a sector's top-companies
// list (ordered by market weight), identified by its Yahoo sector slug.
func (c *Client) fetchSectorPeers(ctx context.Context, slug string, n int) ([]string, error) {
	u := fmt.Sprintf("%s/v1/finance/sectors/%s?crumb=%s", c.baseURL, slug, url.QueryEscape(c.crumb))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("executing request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: status %d", ErrAPIError, resp.StatusCode)
	}

	var payload struct {
		Data struct {
			TopCompanies []struct {
				Symbol string `json:"symbol"`
			} `json:"topCompanies"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}

	symbols := make([]string, 0, n)
	for i, tc := range payload.Data.TopCompanies {
		if i >= n {
			break
		}
		symbols = append(symbols, tc.Symbol)
	}
	if len(symbols) == 0 {
		return nil, fmt.Errorf("%w: no companies found for sector %q", ErrAPIError, slug)
	}
	return symbols, nil
}

// valuationAggregateInputs holds the raw figures needed to fold one peer
// company into a sector's market-cap-weighted P/E and EV/EBITDA aggregate.
type valuationAggregateInputs struct {
	marketCap       float64
	netIncome       float64
	enterpriseValue float64
	ebitda          float64
}

// maxSaneValuationRatio bounds implied P/E and EV/EBITDA for a peer to be
// folded into a sector aggregate. Yahoo's sector top-companies list
// occasionally includes a ticker with corrupted fundamentals (e.g. a recently
// merged or renamed symbol); one such outlier can otherwise dominate the sum.
const maxSaneValuationRatio = 500

// sane reports whether these inputs are plausible enough to include in a
// sector aggregate: positive enterprise value and EBITDA, non-zero net
// income, and implied ratios within a sane bound.
func (in valuationAggregateInputs) sane() bool {
	if in.netIncome == 0 || in.enterpriseValue <= 0 || in.ebitda <= 0 {
		return false
	}
	impliedPE := in.marketCap / in.netIncome
	impliedEVToEBITDA := in.enterpriseValue / in.ebitda
	return math.Abs(impliedPE) <= maxSaneValuationRatio && math.Abs(impliedEVToEBITDA) <= maxSaneValuationRatio
}

func (c *Client) fetchValuationAggregateInputs(ctx context.Context, symbol string) (valuationAggregateInputs, bool, error) {
	var out struct {
		SummaryDetail struct {
			MarketCap rawValue `json:"marketCap"`
		} `json:"summaryDetail"`
		DefaultKeyStatistics struct {
			EnterpriseValue   rawValue `json:"enterpriseValue"`
			NetIncomeToCommon rawValue `json:"netIncomeToCommon"`
		} `json:"defaultKeyStatistics"`
		FinancialData struct {
			EBITDA rawValue `json:"ebitda"`
		} `json:"financialData"`
	}
	found, err := c.fetchQuoteSummary(ctx, symbol, "summaryDetail,defaultKeyStatistics,financialData", &out)
	if err != nil || !found {
		return valuationAggregateInputs{}, found, err
	}
	return valuationAggregateInputs{
		marketCap:       out.SummaryDetail.MarketCap.Raw,
		netIncome:       out.DefaultKeyStatistics.NetIncomeToCommon.Raw,
		enterpriseValue: out.DefaultKeyStatistics.EnterpriseValue.Raw,
		ebitda:          out.FinancialData.EBITDA.Raw,
	}, true, nil
}

// PriceToBook holds the price/book ratio for a symbol.
type PriceToBook struct {
	Symbol         string  `json:"symbol"`         // Yahoo Finance ticker
	Ratio          float64 `json:"ratio"`          // price / book value per share
	Interpretation string  `json:"interpretation"` // plain-language read; compare against sector peers
}

func describePriceToBook(r float64) string {
	switch {
	case r <= 0:
		return "No price/book ratio reported (or negative book value) for this symbol."
	case r < 1:
		return "Below 1x: trading under book value — potentially undervalued, or the market doubts asset quality. Common for banks and asset-heavy firms; investigate before reading as a bargain."
	case r <= 3:
		return "Roughly 1x–3x: a typical book multiple. Compare against sector peers."
	default:
		return "Above 3x: valued well above net assets, pricing in intangibles or growth. Normal for asset-light businesses. Compare against sector peers."
	}
}

// GetPriceToBook returns the price/book ratio for a stock ticker.
func (c *Client) GetPriceToBook(ctx context.Context, ticker string) (*PriceToBook, error) {
	m, err := c.fetchModules(ctx, ticker, "defaultKeyStatistics")
	if err != nil {
		return nil, err
	}
	return m.priceToBook(ticker), nil
}

// FreeCashFlowYield holds trailing free cash flow expressed as a yield on market cap.
// Yield is 0 when MarketCap is 0 (division guarded).
type FreeCashFlowYield struct {
	Symbol         string  `json:"symbol"`         // Yahoo Finance ticker
	FCF            float64 `json:"fcf"`            // trailing twelve-month free cash flow
	MarketCap      float64 `json:"marketCap"`      // market capitalization
	Yield          float64 `json:"yield"`          // FCF / MarketCap × 100, as a percentage
	Interpretation string  `json:"interpretation"` // plain-language read of the yield
}

func describeFreeCashFlowYield(yield, marketCap float64) string {
	switch {
	case marketCap == 0:
		return "Market cap is zero or unavailable: free cash flow yield cannot be computed."
	case yield < 0:
		return "Negative FCF yield: the business burns cash. Normal for early-growth or heavy-capex phases, a warning if sustained."
	case yield < 2:
		return "Below 2%: low cash return relative to market value — expensive on a cash basis, or reinvesting heavily for growth."
	case yield <= 5:
		return "Roughly 2%–5%: a moderate cash yield for an established business."
	default:
		return "Above 5%: high cash generation relative to market value — cheap on a cash basis, provided the FCF is sustainable."
	}
}

// GetFreeCashFlowYield returns trailing free cash flow as a yield on market cap for a stock ticker.
func (c *Client) GetFreeCashFlowYield(ctx context.Context, ticker string) (*FreeCashFlowYield, error) {
	m, err := c.fetchModules(ctx, ticker, "financialData,summaryDetail")
	if err != nil {
		return nil, err
	}
	return m.freeCashFlowYield(ticker), nil
}

// ProfitMargin holds the net profit margin (percentage) for a symbol.
type ProfitMargin struct {
	Symbol         string  `json:"symbol"`         // Yahoo Finance ticker
	Margin         float64 `json:"margin"`         // net income / revenue, as a percentage
	Interpretation string  `json:"interpretation"` // plain-language read; compare against sector peers
}

func describeProfitMargin(pct float64) string {
	switch {
	case pct < 0:
		return "Negative net margin: unprofitable at the bottom line. Common for early-growth firms, a warning if sustained."
	case pct < 5:
		return "Thin net margin (<5%): little profit per dollar of sales — typical for low-margin sectors (retail, distribution). Compare against sector peers."
	case pct <= 20:
		return "Moderate net margin (5%–20%): a solid profitability range for most businesses."
	default:
		return "High net margin (>20%): strong pricing power or a capital-light model. Compare against sector peers."
	}
}

// GetProfitMargin returns the net profit margin for a stock ticker.
func (c *Client) GetProfitMargin(ctx context.Context, ticker string) (*ProfitMargin, error) {
	m, err := c.fetchModules(ctx, ticker, "financialData")
	if err != nil {
		return nil, err
	}
	return m.profitMargin(ticker), nil
}

// OperatingMargin holds the operating margin (percentage) for a symbol.
type OperatingMargin struct {
	Symbol         string  `json:"symbol"`         // Yahoo Finance ticker
	Margin         float64 `json:"margin"`         // operating income / revenue, as a percentage
	Interpretation string  `json:"interpretation"` // plain-language read; compare against sector peers
}

func describeOperatingMargin(pct float64) string {
	switch {
	case pct < 0:
		return "Negative operating margin: core operations lose money before interest and tax. A warning unless in an early-growth phase."
	case pct < 10:
		return "Thin operating margin (<10%): limited profit from core operations. Compare against sector peers."
	case pct <= 25:
		return "Healthy operating margin (10%–25%): core operations are solidly profitable."
	default:
		return "High operating margin (>25%): efficient core operations with strong pricing power. Compare against sector peers."
	}
}

// GetOperatingMargin returns the operating margin for a stock ticker.
func (c *Client) GetOperatingMargin(ctx context.Context, ticker string) (*OperatingMargin, error) {
	m, err := c.fetchModules(ctx, ticker, "financialData")
	if err != nil {
		return nil, err
	}
	return m.operatingMargin(ticker), nil
}

// describeYoYGrowth renders a plain-language year-over-year growth reading for label.
func describeYoYGrowth(pct float64, label string) string {
	switch {
	case pct > 0:
		return fmt.Sprintf("%s grew %.1f%% year over year.", label, pct)
	case pct < 0:
		return fmt.Sprintf("%s fell %.1f%% year over year.", label, -pct)
	default:
		return label + " was flat year over year (or no figure reported)."
	}
}

// QuarterlyEarningsGrowth holds the most recent quarter's year-over-year earnings growth (percentage).
type QuarterlyEarningsGrowth struct {
	Symbol         string  `json:"symbol"`         // Yahoo Finance ticker
	Growth         float64 `json:"growth"`         // latest quarter earnings vs the year-ago quarter, as a percentage
	Interpretation string  `json:"interpretation"` // plain-language read of the growth
}

// GetQuarterlyEarningsGrowth returns the latest quarter's year-over-year earnings growth for a stock ticker.
func (c *Client) GetQuarterlyEarningsGrowth(ctx context.Context, ticker string) (*QuarterlyEarningsGrowth, error) {
	m, err := c.fetchModules(ctx, ticker, "defaultKeyStatistics")
	if err != nil {
		return nil, err
	}
	return m.quarterlyEarningsGrowth(ticker), nil
}

// QuarterlyRevenueGrowth holds the most recent quarter's year-over-year revenue growth (percentage).
type QuarterlyRevenueGrowth struct {
	Symbol         string  `json:"symbol"`         // Yahoo Finance ticker
	Growth         float64 `json:"growth"`         // latest quarter revenue vs the year-ago quarter, as a percentage
	Interpretation string  `json:"interpretation"` // plain-language read of the growth
}

// GetQuarterlyRevenueGrowth returns the latest quarter's year-over-year revenue growth for a stock ticker.
func (c *Client) GetQuarterlyRevenueGrowth(ctx context.Context, ticker string) (*QuarterlyRevenueGrowth, error) {
	m, err := c.fetchModules(ctx, ticker, "financialData")
	if err != nil {
		return nil, err
	}
	return m.quarterlyRevenueGrowth(ticker), nil
}

// Cash holds total cash and short-term investments on the balance sheet.
type Cash struct {
	Symbol         string  `json:"symbol"`         // Yahoo Finance ticker
	Cash           float64 `json:"cash"`           // total cash and equivalents, in the reporting currency
	Interpretation string  `json:"interpretation"` // plain-language note
}

// GetCash returns total cash and equivalents for a stock ticker.
func (c *Client) GetCash(ctx context.Context, ticker string) (*Cash, error) {
	m, err := c.fetchModules(ctx, ticker, "financialData")
	if err != nil {
		return nil, err
	}
	return m.cash(ticker), nil
}

// Debt holds total debt (short- and long-term borrowings) on the balance sheet.
type Debt struct {
	Symbol         string  `json:"symbol"`         // Yahoo Finance ticker
	Debt           float64 `json:"debt"`           // total debt, in the reporting currency
	Interpretation string  `json:"interpretation"` // plain-language note
}

// GetDebt returns total debt for a stock ticker.
func (c *Client) GetDebt(ctx context.Context, ticker string) (*Debt, error) {
	m, err := c.fetchModules(ctx, ticker, "financialData")
	if err != nil {
		return nil, err
	}
	return m.debt(ticker), nil
}

// DividendYield holds the forward dividend yield (percentage) for a symbol.
// Yield is 0 for companies that pay no dividend — a valid state, not an error.
type DividendYield struct {
	Symbol         string  `json:"symbol"`         // Yahoo Finance ticker
	Yield          float64 `json:"yield"`          // annual dividend / price, as a percentage
	Interpretation string  `json:"interpretation"` // plain-language read of the yield
}

func describeDividendYield(pct float64) string {
	switch {
	case pct <= 0:
		return "No dividend: the company returns no cash to shareholders via dividends (it may still buy back stock or reinvest)."
	case pct < 2:
		return "Low yield (<2%): modest income, often paired with reinvestment for growth."
	case pct <= 5:
		return "Moderate yield (2%–5%): a typical income range. Check the payout ratio for sustainability."
	default:
		return "High yield (>5%): attractive income, but verify sustainability — an unusually high yield can signal a depressed price or an at-risk payout."
	}
}

// GetDividendYield returns the dividend yield for a stock ticker. A zero yield (no dividend) is valid, not an error.
func (c *Client) GetDividendYield(ctx context.Context, ticker string) (*DividendYield, error) {
	m, err := c.fetchModules(ctx, ticker, "summaryDetail")
	if err != nil {
		return nil, err
	}
	return m.dividendYield(ticker), nil
}

// PayoutRatio holds the dividend payout ratio (percentage) for a symbol.
// Ratio is 0 for companies that pay no dividend — a valid state, not an error.
type PayoutRatio struct {
	Symbol         string  `json:"symbol"`         // Yahoo Finance ticker
	Ratio          float64 `json:"ratio"`          // dividends / earnings, as a percentage
	Interpretation string  `json:"interpretation"` // plain-language read of the ratio
}

func describePayoutRatio(pct float64) string {
	switch {
	case pct <= 0:
		return "No dividend payout (or no positive earnings to measure against)."
	case pct < 60:
		return "Comfortable payout (<60%): dividends are well covered by earnings, leaving room to reinvest and to sustain the payout in a downturn."
	case pct <= 100:
		return "High payout (60%–100%): most earnings go to dividends, leaving little buffer. Sustainable only while earnings hold."
	default:
		return "Payout above 100%: paying out more than it earns — funded from reserves or debt. Not sustainable indefinitely; watch for a cut."
	}
}

// GetPayoutRatio returns the dividend payout ratio for a stock ticker. A zero ratio (no dividend) is valid, not an error.
func (c *Client) GetPayoutRatio(ctx context.Context, ticker string) (*PayoutRatio, error) {
	m, err := c.fetchModules(ctx, ticker, "summaryDetail")
	if err != nil {
		return nil, err
	}
	return m.payoutRatio(ticker), nil
}

// PayoutDate holds the next (or most recent) dividend payment date for a symbol.
// Date is the zero time when Yahoo reports no dividend date.
type PayoutDate struct {
	Symbol         string    `json:"symbol"`         // Yahoo Finance ticker
	Date           time.Time `json:"date"`           // dividend payment date; zero when none is known
	Interpretation string    `json:"interpretation"` // plain-language note
}

func describePayoutDate(t time.Time) string {
	if t.IsZero() {
		return "No dividend payment date reported — the company may not pay a dividend."
	}
	return "Scheduled dividend payment date. Buy before the ex-dividend date to be eligible for the next payment."
}

// GetPayoutDate returns the dividend payment date for a stock ticker. A missing date (no dividend) is valid, not an error.
func (c *Client) GetPayoutDate(ctx context.Context, ticker string) (*PayoutDate, error) {
	m, err := c.fetchModules(ctx, ticker, "calendarEvents")
	if err != nil {
		return nil, err
	}
	return m.payoutDate(ticker), nil
}

// GetMonthlyBar returns the OHLC data for a symbol in a given month. Forex pairs like "USD-EUR" are resolved automatically.
func (c *Client) GetMonthlyBar(ctx context.Context, ticker string, year, month int) (*HistoricalBar, error) {
	if err := c.ensureCrumb(ctx); err != nil {
		return nil, err
	}

	bar, err := c.doGetMonthlyBar(ctx, ticker, year, month)
	if err != nil {
		return nil, err
	}

	// Attempt forex pair format for unrecognized symbols.
	if (bar == nil || bar.Close == 0) && reForexPair.MatchString(ticker) {
		m := reForexPair.FindStringSubmatch(ticker)
		bar, err = c.doGetMonthlyBar(ctx, m[1]+m[2]+"=X", year, month)
		if err != nil {
			return nil, err
		}
	}

	if bar == nil || bar.Close == 0 {
		return nil, fmt.Errorf("%w: %s", ErrTickerNotFound, ticker)
	}

	bar.Symbol = ticker
	return bar, nil
}

func (c *Client) doGetMonthlyBar(ctx context.Context, symbol string, year, month int) (*HistoricalBar, error) {
	// Calculate period1 (first second of the month) and period2 (first second of next month)
	start := time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC)
	bars, err := c.fetchMonthlyOHLC(ctx, symbol, start, start.AddDate(0, 1, 0))
	if err != nil || bars == nil {
		return nil, err
	}

	open := bars.Open[0]
	high := bars.High[0]
	low := bars.Low[0]
	closePrice := bars.Close[0]
	avg := (open + high + low + closePrice) / 4

	return &HistoricalBar{
		Year:  year,
		Month: month,
		Open:  open,
		High:  high,
		Low:   low,
		Close: closePrice,
		Avg:   avg,
	}, nil
}

// monthlyOHLC holds parallel per-month OHLC series from the chart endpoint.
// Yahoo reports missing values as null, which decode to 0.
type monthlyOHLC struct {
	Open  []float64 `json:"open"`
	High  []float64 `json:"high"`
	Low   []float64 `json:"low"`
	Close []float64 `json:"close"`
}

// fetchMonthlyOHLC fetches 1mo bars for symbol in [period1, period2) (requires crumb).
// It returns nil, nil when Yahoo has no bars for the symbol.
func (c *Client) fetchMonthlyOHLC(ctx context.Context, symbol string, period1, period2 time.Time) (*monthlyOHLC, error) {
	u, err := url.Parse(fmt.Sprintf("%s/v7/finance/chart/%s", c.baseURL, symbol))
	if err != nil {
		return nil, fmt.Errorf("parsing url: %w", err)
	}
	q := u.Query()
	q.Set("interval", "1mo")
	q.Set("period1", fmt.Sprintf("%d", period1.Unix()))
	q.Set("period2", fmt.Sprintf("%d", period2.Unix()))
	q.Set("crumb", c.crumb)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("executing request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode == http.StatusBadRequest {
		var errBody struct {
			Chart struct {
				Error struct {
					Description string `json:"description"`
				} `json:"error"`
			} `json:"chart"`
		}
		if jsonErr := json.NewDecoder(resp.Body).Decode(&errBody); jsonErr == nil && errBody.Chart.Error.Description != "" {
			return nil, fmt.Errorf("%w: %s", ErrNoData, errBody.Chart.Error.Description)
		}
		return nil, ErrNoData
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: status %d", ErrAPIError, resp.StatusCode)
	}

	var payload struct {
		Chart struct {
			Result []struct {
				Indicators struct {
					Quote []monthlyOHLC `json:"quote"`
				} `json:"indicators"`
			} `json:"result"`
			Error interface{} `json:"error"`
		} `json:"chart"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}

	if payload.Chart.Error != nil {
		return nil, fmt.Errorf("%w: %v", ErrAPIError, payload.Chart.Error)
	}

	if len(payload.Chart.Result) == 0 || len(payload.Chart.Result[0].Indicators.Quote) == 0 {
		return nil, nil
	}
	bars := payload.Chart.Result[0].Indicators.Quote[0]
	n := len(bars.Close)
	if n == 0 || len(bars.Open) < n || len(bars.High) < n || len(bars.Low) < n {
		return nil, nil
	}
	return &bars, nil
}

// GetYearlyBar returns yearly OHLC data by aggregating the year's monthly bars (one request). Forex pairs like "USD-EUR" are resolved automatically.
func (c *Client) GetYearlyBar(ctx context.Context, ticker string, year int) (*YearlyBar, error) {
	if err := c.ensureCrumb(ctx); err != nil {
		return nil, err
	}

	bar, err := c.doGetYearlyBar(ctx, ticker, year)
	if err != nil {
		return nil, err
	}

	// Attempt forex pair format for unrecognized symbols.
	if (bar == nil || bar.Close == 0) && reForexPair.MatchString(ticker) {
		m := reForexPair.FindStringSubmatch(ticker)
		bar, err = c.doGetYearlyBar(ctx, m[1]+m[2]+"=X", year)
		if err != nil {
			return nil, err
		}
	}

	if bar == nil || bar.Close == 0 {
		return nil, fmt.Errorf("%w: %s", ErrTickerNotFound, ticker)
	}

	bar.Symbol = ticker
	return bar, nil
}

func (c *Client) doGetYearlyBar(ctx context.Context, symbol string, year int) (*YearlyBar, error) {
	start := time.Date(year, time.January, 1, 0, 0, 0, 0, time.UTC)
	bars, err := c.fetchMonthlyOHLC(ctx, symbol, start, start.AddDate(1, 0, 0))
	if err != nil || bars == nil {
		return nil, err
	}

	// Aggregate across every month, skipping null (zero) values from missing bars.
	var open, high, low, closePrice float64
	for i := range bars.Close {
		if open == 0 {
			open = bars.Open[i]
		}
		if bars.High[i] > high {
			high = bars.High[i]
		}
		if l := bars.Low[i]; l != 0 && (low == 0 || l < low) {
			low = l
		}
		if bars.Close[i] != 0 {
			closePrice = bars.Close[i]
		}
	}

	avg := (open + high + low + closePrice) / 4

	return &YearlyBar{
		Year:  year,
		Open:  open,
		High:  high,
		Low:   low,
		Close: closePrice,
		Avg:   avg,
	}, nil
}

// NormalizeTicker converts broker tickers to Yahoo Finance format.
// e.g. "BRK B" → "BRK-B"
func NormalizeTicker(sym string) string {
	return strings.ReplaceAll(sym, " ", "-")
}

// FetchMonthlyBar returns the closing price for a symbol in a given calendar month
// using the v8 chart endpoint — no crumb or consent flow required, works in Docker.
// Returns ErrNoData when Yahoo has no data for the requested period.
func (c *Client) FetchMonthlyBar(ctx context.Context, symbol string, year, month int) (float64, error) {
	period1 := time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC).Unix()
	period2 := time.Date(year, time.Month(month+1), 1, 0, 0, 0, 0, time.UTC).Unix()

	rawURL := fmt.Sprintf(
		"%s/v8/finance/chart/%s?interval=1mo&period1=%d&period2=%d",
		c.v8BaseURL, symbol, period1, period2,
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return 0, fmt.Errorf("%w: %s", ErrTickerNotFound, symbol)
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("%w: HTTP %d for %s", ErrAPIError, resp.StatusCode, symbol)
	}

	var payload struct {
		Chart struct {
			Result []struct {
				Indicators struct {
					Quote []struct {
						Close []float64 `json:"close"`
					} `json:"quote"`
				} `json:"indicators"`
			} `json:"result"`
			Error interface{} `json:"error"`
		} `json:"chart"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return 0, err
	}
	if payload.Chart.Error != nil {
		return 0, fmt.Errorf("%w: %v", ErrNoData, payload.Chart.Error)
	}
	if len(payload.Chart.Result) == 0 ||
		len(payload.Chart.Result[0].Indicators.Quote) == 0 ||
		len(payload.Chart.Result[0].Indicators.Quote[0].Close) == 0 {
		return 0, fmt.Errorf("%w: %s %d/%02d", ErrNoData, symbol, year, month)
	}
	cls := payload.Chart.Result[0].Indicators.Quote[0].Close[0]
	if cls == 0 {
		return 0, fmt.Errorf("%w: zero close for %s %d/%02d", ErrNoData, symbol, year, month)
	}
	return cls, nil
}

// FetchQuotes returns a map of symbol → current price for each symbol in the list,
// fetching in parallel via the v8 chart endpoint (no crumb required).
// Both the original and normalized ticker are stored in the result map.
// Partial results are returned when only some fetches fail.
func (c *Client) FetchQuotes(ctx context.Context, symbols []string) (map[string]float64, error) {
	type result struct {
		sym   string
		price float64
		err   error
	}

	ch := make(chan result, len(symbols))
	var wg sync.WaitGroup

	for _, sym := range symbols {
		wg.Add(1)
		go func(sym string) {
			defer wg.Done()
			price, err := c.fetchOneChart(ctx, NormalizeTicker(sym))
			ch <- result{sym, price, err}
		}(sym)
	}

	wg.Wait()
	close(ch)

	out := make(map[string]float64, len(symbols))
	var errs []string
	for r := range ch {
		if r.err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", r.sym, r.err))
			continue
		}
		out[r.sym] = r.price
		out[NormalizeTicker(r.sym)] = r.price
	}

	if len(errs) > 0 && len(out) == 0 {
		return nil, fmt.Errorf("all price fetches failed: %s", strings.Join(errs[:min(3, len(errs))], "; "))
	}
	return out, nil
}

// FetchFXRates returns spot rates for each currency relative to base (e.g. "USD"),
// fetching in parallel via the v8 chart endpoint. The base currency always gets rate 1.0.
// Partial results are returned when only some fetches fail.
func (c *Client) FetchFXRates(ctx context.Context, currencies []string, base string) (map[string]float64, error) {
	rates := map[string]float64{base: 1.0}
	var toFetch []string
	for _, cur := range currencies {
		if cur != "" && cur != base {
			toFetch = append(toFetch, cur)
		}
	}
	if len(toFetch) == 0 {
		return rates, nil
	}

	type result struct {
		currency string
		rate     float64
		err      error
	}
	ch := make(chan result, len(toFetch))
	var wg sync.WaitGroup

	for _, cur := range toFetch {
		wg.Add(1)
		go func(cur string) {
			defer wg.Done()
			rate, err := c.fetchOneChart(ctx, cur+base+"=X")
			ch <- result{cur, rate, err}
		}(cur)
	}
	wg.Wait()
	close(ch)

	var errs []string
	for r := range ch {
		if r.err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", r.currency, r.err))
			continue
		}
		rates[r.currency] = r.rate
	}
	if len(errs) > 0 && len(rates) == 1 {
		return nil, fmt.Errorf("all FX fetches failed: %s", strings.Join(errs, "; "))
	}
	return rates, nil
}

type chartResponse struct {
	Chart struct {
		Result []struct {
			Meta struct {
				RegularMarketPrice float64 `json:"regularMarketPrice"`
				FiftyTwoWeekHigh   float64 `json:"fiftyTwoWeekHigh"`
				FiftyTwoWeekLow    float64 `json:"fiftyTwoWeekLow"`
			} `json:"meta"`
		} `json:"result"`
		Error interface{} `json:"error"`
	} `json:"chart"`
}

// fetchChartMeta fetches the v8 chart meta block for a symbol (no crumb required).
func (c *Client) fetchChartMeta(ctx context.Context, symbol string) (*chartResponse, error) {
	rawURL := fmt.Sprintf("%s/v8/finance/chart/%s?interval=1d&range=1d", c.v8BaseURL, symbol)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: HTTP %d", ErrAPIError, resp.StatusCode)
	}

	var cr chartResponse
	if err := json.NewDecoder(resp.Body).Decode(&cr); err != nil {
		return nil, err
	}
	return &cr, nil
}

func (c *Client) fetchOneChart(ctx context.Context, symbol string) (float64, error) {
	cr, err := c.fetchChartMeta(ctx, symbol)
	if err != nil {
		return 0, err
	}
	if len(cr.Chart.Result) == 0 {
		return 0, fmt.Errorf("%w: %s", ErrTickerNotFound, symbol)
	}
	price := cr.Chart.Result[0].Meta.RegularMarketPrice
	if price == 0 {
		return 0, fmt.Errorf("%w: %s", ErrTickerNotFound, symbol)
	}
	return price, nil
}

// FiftyTwoWeekRange holds the 52-week high/low price range for a symbol.
type FiftyTwoWeekRange struct {
	Symbol  string  `json:"symbol"` // Yahoo Finance ticker
	High    float64 `json:"high"`
	Low     float64 `json:"low"`
	Current float64 `json:"current"` // regular market price
	Pct     float64 `json:"pct"`     // position of Current between Low (0) and High (1)
}

// FetchFiftyTwoWeekRange returns the 52-week high/low for a ticker using the v8 chart
// endpoint — no crumb or consent flow required. Forex pairs like "USD-EUR" are resolved automatically.
func (c *Client) FetchFiftyTwoWeekRange(ctx context.Context, ticker string) (*FiftyTwoWeekRange, error) {
	rng, err := c.doFetchFiftyTwoWeekRange(ctx, NormalizeTicker(ticker))
	if err != nil {
		return nil, err
	}

	// Attempt forex pair format for unrecognized symbols.
	if (rng == nil || (rng.High == 0 && rng.Low == 0)) && reForexPair.MatchString(ticker) {
		m := reForexPair.FindStringSubmatch(ticker)
		rng, err = c.doFetchFiftyTwoWeekRange(ctx, m[1]+m[2]+"=X")
		if err != nil {
			return nil, err
		}
	}

	if rng == nil || (rng.High == 0 && rng.Low == 0) {
		return nil, fmt.Errorf("%w: %s", ErrTickerNotFound, ticker)
	}

	rng.Symbol = ticker
	return rng, nil
}

func (c *Client) doFetchFiftyTwoWeekRange(ctx context.Context, symbol string) (*FiftyTwoWeekRange, error) {
	cr, err := c.fetchChartMeta(ctx, symbol)
	if err != nil {
		return nil, err
	}
	if len(cr.Chart.Result) == 0 {
		return nil, nil
	}
	meta := cr.Chart.Result[0].Meta
	rng := &FiftyTwoWeekRange{
		High:    meta.FiftyTwoWeekHigh,
		Low:     meta.FiftyTwoWeekLow,
		Current: meta.RegularMarketPrice,
	}
	if rng.High > rng.Low {
		rng.Pct = (rng.Current - rng.Low) / (rng.High - rng.Low)
		if rng.Pct < 0 {
			rng.Pct = 0
		} else if rng.Pct > 1 {
			rng.Pct = 1
		}
	}
	return rng, nil
}

// PerformanceReturns holds percentage price change over several look-back periods.
// A period is 0 when the symbol has no trading history that far back (e.g. a recent IPO).
type PerformanceReturns struct {
	Symbol    string  `json:"symbol"`    // Yahoo Finance ticker
	Today     float64 `json:"today"`     // % change since the previous close
	OneWeek   float64 `json:"oneWeek"`   // % change over the trailing 1 week
	OneMonth  float64 `json:"oneMonth"`  // % change over the trailing 1 month
	YTD       float64 `json:"ytd"`       // % change since Jan 1 of the current year
	OneYear   float64 `json:"oneYear"`   // % change over the trailing 1 year
	ThreeYear float64 `json:"threeYear"` // % change over the trailing 3 years
	FiveYear  float64 `json:"fiveYear"`  // % change over the trailing 5 years
	TenYear   float64 `json:"tenYear"`   // % change over the trailing 10 years
}

type chartHistoryResponse struct {
	Chart struct {
		Result []struct {
			Meta struct {
				RegularMarketPrice float64 `json:"regularMarketPrice"`
			} `json:"meta"`
			Timestamp  []int64 `json:"timestamp"`
			Indicators struct {
				Quote []struct {
					Close []float64 `json:"close"`
				} `json:"quote"`
			} `json:"indicators"`
		} `json:"result"`
		Error interface{} `json:"error"`
	} `json:"chart"`
}

// fetchPriceHistory fetches 10 years of daily closes for a symbol (no crumb required).
func (c *Client) fetchPriceHistory(ctx context.Context, symbol string) (*chartHistoryResponse, error) {
	rawURL := fmt.Sprintf("%s/v8/finance/chart/%s?interval=1d&range=10y", c.v8BaseURL, symbol)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: HTTP %d", ErrAPIError, resp.StatusCode)
	}

	var cr chartHistoryResponse
	if err := json.NewDecoder(resp.Body).Decode(&cr); err != nil {
		return nil, err
	}
	return &cr, nil
}

// closeAtOrBefore returns the last non-zero close at or before target (unix seconds),
// assuming timestamps is sorted ascending.
// closeAtOrBefore compares by calendar date rather than exact timestamp: intraday
// trading timestamps (e.g. market open) can fall later in the day than target's
// time-of-day even when they land on the same or an earlier calendar date.
func closeAtOrBefore(timestamps []int64, closes []float64, target time.Time) (float64, bool) {
	targetDay := target.Truncate(24 * time.Hour)
	price, found := 0.0, false
	for i, ts := range timestamps {
		day := time.Unix(ts, 0).UTC().Truncate(24 * time.Hour)
		if day.After(targetDay) {
			break
		}
		if i < len(closes) && closes[i] != 0 {
			price, found = closes[i], true
		}
	}
	return price, found
}

// FetchPerformance returns today, 1-week, 1-month, YTD, 1-year, 3-year, 5-year, and 10-year
// percentage price change for a ticker using the v8 chart endpoint — no crumb or consent flow
// required. Forex pairs like "USD-EUR" are resolved automatically. A period is 0 when history
// doesn't reach that far back.
func (c *Client) FetchPerformance(ctx context.Context, ticker string) (*PerformanceReturns, error) {
	perf, err := c.doFetchPerformance(ctx, NormalizeTicker(ticker))
	if err != nil {
		return nil, err
	}

	// Attempt forex pair format for unrecognized symbols.
	if perf == nil && reForexPair.MatchString(ticker) {
		m := reForexPair.FindStringSubmatch(ticker)
		perf, err = c.doFetchPerformance(ctx, m[1]+m[2]+"=X")
		if err != nil {
			return nil, err
		}
	}

	if perf == nil {
		return nil, fmt.Errorf("%w: %s", ErrTickerNotFound, ticker)
	}

	perf.Symbol = ticker
	return perf, nil
}

func (c *Client) doFetchPerformance(ctx context.Context, symbol string) (*PerformanceReturns, error) {
	cr, err := c.fetchPriceHistory(ctx, symbol)
	if err != nil {
		return nil, err
	}
	if len(cr.Chart.Result) == 0 {
		return nil, nil
	}
	result := cr.Chart.Result[0]
	if len(result.Indicators.Quote) == 0 || len(result.Timestamp) == 0 {
		return nil, nil
	}
	closes := result.Indicators.Quote[0].Close

	current := result.Meta.RegularMarketPrice
	if current == 0 {
		// fall back to the most recent close in the series
		for i := len(closes) - 1; i >= 0; i-- {
			if closes[i] != 0 {
				current = closes[i]
				break
			}
		}
	}
	if current == 0 {
		return nil, nil
	}

	now := time.Now().UTC()
	pctSince := func(target time.Time) float64 {
		start, found := closeAtOrBefore(result.Timestamp, closes, target)
		if !found || start == 0 {
			return 0
		}
		return (current - start) / start * 100
	}

	return &PerformanceReturns{
		Today:     pctSince(now.AddDate(0, 0, -1)),
		OneWeek:   pctSince(now.AddDate(0, 0, -7)),
		OneMonth:  pctSince(now.AddDate(0, -1, 0)),
		YTD:       pctSince(time.Date(now.Year(), 1, 1, 0, 0, 0, 0, time.UTC)),
		OneYear:   pctSince(now.AddDate(-1, 0, 0)),
		ThreeYear: pctSince(now.AddDate(-3, 0, 0)),
		FiveYear:  pctSince(now.AddDate(-5, 0, 0)),
		TenYear:   pctSince(now.AddDate(-10, 0, 0)),
	}, nil
}

// HealthRating is a coarse read on a company's financial soundness — cash generation,
// earnings quality, and leverage. It says nothing about whether the stock is cheap or
// expensive; pair it with ValuationRating for that.
type HealthRating string

// HealthRating values, from strongest to weakest.
const (
	HealthHealthy   HealthRating = "healthy"
	HealthFair      HealthRating = "fair"
	HealthWeak      HealthRating = "weak"
	HealthUnhealthy HealthRating = "unhealthy"
)

// ClassifyHealth scores financial health from already-fetched indicators — free cash
// flow sign, operating-cash-flow/net-income quality, and debt-to-equity. Any argument
// may be nil if that indicator failed to fetch; the rating is based on whatever is
// available. Compare against sector peers: capital-heavy industries run structurally
// higher leverage, and that alone shouldn't read as unhealthy.
func ClassifyHealth(fcf *FreeCashFlow, cfq *CashFlowQuality, d2e *DebtToEquity) (HealthRating, string) {
	score := 0
	var notes []string

	if fcf != nil {
		switch {
		case fcf.FCF > 0:
			score++
			notes = append(notes, "positive free cash flow")
		case fcf.FCF < 0:
			score--
			notes = append(notes, "negative free cash flow")
		}
	}
	if cfq != nil && cfq.NetIncome != 0 {
		switch {
		case cfq.Ratio < 0:
			score--
			notes = append(notes, "operating cash flow and net income have opposite signs")
		case cfq.Ratio >= 0.8 && cfq.Ratio <= 1.3:
			score++
			notes = append(notes, "earnings well backed by cash")
		default:
			notes = append(notes, "cash flow/earnings ratio far from 1x")
		}
	}
	if d2e != nil {
		switch {
		case d2e.Ratio < 100:
			score++
			notes = append(notes, "equity-funded balance sheet")
		case d2e.Ratio >= 200:
			score--
			notes = append(notes, "high leverage")
		default:
			notes = append(notes, "moderate leverage")
		}
	}

	if len(notes) == 0 {
		return HealthFair, "not enough data to assess health — treating as neutral"
	}

	reason := strings.Join(notes, "; ") + ". Compare against sector peers, not in isolation."

	switch {
	case score >= 2:
		return HealthHealthy, reason
	case score <= -2:
		return HealthUnhealthy, reason
	case score == -1:
		return HealthWeak, reason
	default:
		return HealthFair, reason
	}
}

// ValuationRating is a coarse read on whether the market price looks cheap or expensive
// relative to earnings and operating cash flow. It says nothing about the underlying
// business's soundness; pair it with HealthRating for that.
type ValuationRating string

// ValuationRating values, from cheapest to most expensive; Unclear when there isn't
// enough usable data.
const (
	ValuationUndervalued ValuationRating = "undervalued"
	ValuationFair        ValuationRating = "fair"
	ValuationOvervalued  ValuationRating = "overvalued"
	ValuationUnclear     ValuationRating = "unclear"
)

// ClassifyValuation scores valuation from already-fetched indicators — the forward vs.
// trailing P/E trend and the EV/EBITDA level. Either argument may be nil or carry
// unavailable figures; the rating is based on whatever is usable. Compare against
// sector peers: capital-light or high-growth sectors trade structurally higher.
func ClassifyValuation(pe *PERatio, ev *EVToEBITDA) (ValuationRating, string) {
	score := 0
	var notes []string

	if pe != nil && pe.PE > 0 && pe.ForwardPE > 0 {
		switch {
		case pe.ForwardPE < pe.PE:
			score++
			notes = append(notes, "forward P/E below trailing (earnings expected to grow)")
		case pe.ForwardPE > pe.PE:
			score--
			notes = append(notes, "forward P/E above trailing (earnings expected to shrink)")
		default:
			notes = append(notes, "forward P/E flat vs trailing")
		}
	}
	if ev != nil && ev.Ratio > 0 {
		switch {
		case ev.Ratio < 10:
			score++
			notes = append(notes, "EV/EBITDA below 10x")
		case ev.Ratio > 15:
			score--
			notes = append(notes, "EV/EBITDA above 15x")
		default:
			notes = append(notes, "EV/EBITDA in the 10x-15x fair range")
		}
	}

	if len(notes) == 0 {
		return ValuationUnclear, "not enough data (no positive trailing/forward P/E pair or EV/EBITDA figure) to assess valuation"
	}

	reason := strings.Join(notes, "; ") + ". Compare against sector peers, not an absolute threshold."

	switch {
	case score >= 1:
		return ValuationUndervalued, reason
	case score <= -1:
		return ValuationOvervalued, reason
	default:
		return ValuationFair, reason
	}
}
