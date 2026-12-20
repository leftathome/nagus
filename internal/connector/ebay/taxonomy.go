package ebay

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// ResolvedCategory is one eBay category a configured name resolved to.
type ResolvedCategory struct {
	ID, Name string
}

// categoryTreeUS is the Taxonomy API tree id of EBAY_US.
const categoryTreeUS = "0"

// ResolveCategories turns configured category NAMES into eBay category ids with
// the Taxonomy API (get_category_suggestions on the US tree): every suggestion
// whose name equals the configured name (case-insensitive) counts. A name that
// matches nothing is an error, so a typo fails startup instead of silently
// searching all of eBay. Each call (and the token call) is charged to the
// connector's budget. Ids are never hardcoded: an inferred id is a guess.
func (c *Connector) ResolveCategories(ctx context.Context, names []string) ([]ResolvedCategory, error) {
	if c.cfg.MarketplaceID != DefaultMarketplaceID {
		return nil, fmt.Errorf("ebay: category names resolve against the US tree only, not %s", c.cfg.MarketplaceID)
	}
	token, err := c.token(ctx)
	if err != nil {
		return nil, fmt.Errorf("ebay: get token: %w", err)
	}
	var out []ResolvedCategory
	seen := map[string]bool{}
	for _, name := range names {
		got, err := c.suggest(ctx, token, name)
		if err != nil {
			return nil, fmt.Errorf("ebay: resolve category %q: %w", name, err)
		}
		n := 0
		for _, g := range got {
			if strings.EqualFold(strings.TrimSpace(g.Name), strings.TrimSpace(name)) {
				n++
				if !seen[g.ID] {
					seen[g.ID] = true
					out = append(out, g)
				}
			}
		}
		if n == 0 {
			return nil, fmt.Errorf("ebay: category %q matches no eBay category name (US tree)", name)
		}
	}
	return out, nil
}

func (c *Connector) suggest(ctx context.Context, token, name string) ([]ResolvedCategory, error) {
	reqURL := strings.TrimRight(c.cfg.BaseURL, "/") + "/commerce/taxonomy/v1/category_tree/" + categoryTreeUS +
		"/get_category_suggestions?q=" + url.QueryEscape(name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if err := c.budget.reserve(); err != nil {
		return nil, err
	}
	resp, err := c.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	c.budget.observeRateHeaders(resp.Header)
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("taxonomy endpoint returned status %d: %s", resp.StatusCode, truncate(data, 200))
	}
	var parsed struct {
		Suggestions []struct {
			Category struct {
				ID   string `json:"categoryId"`
				Name string `json:"categoryName"`
			} `json:"category"`
		} `json:"categorySuggestions"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("decode taxonomy response: %w", err)
	}
	var out []ResolvedCategory
	for _, s := range parsed.Suggestions {
		out = append(out, ResolvedCategory{ID: s.Category.ID, Name: s.Category.Name})
	}
	return out, nil
}

// SetCategoryIDs sets the category ids the search is narrowed to. Call it at
// startup, after ResolveCategories and before the first Fetch: it is not safe
// against a concurrent Fetch.
func (c *Connector) SetCategoryIDs(ids []string) { c.cfg.CategoryIDs = ids }
