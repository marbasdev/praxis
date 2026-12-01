package dashboard

import (
	"context"
	"encoding/json"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"praxis/internal/domain"
	"praxis/internal/inference/discovery"
	"praxis/internal/infra/config"
)

func buildPageNums(cur, total int) []string {
	if total <= 7 {
		out := make([]string, total)
		for i := 0; i < total; i++ {
			out[i] = strconv.Itoa(i + 1)
		}
		return out
	}
	out := []string{"1"}
	left := max(2, cur-1)
	right := min(total-1, cur+1)
	if left > 2 {
		out = append(out, "...")
	}
	for p := left; p <= right; p++ {
		out = append(out, strconv.Itoa(p))
	}
	if right < total-1 {
		out = append(out, "...")
	}
	out = append(out, strconv.Itoa(total))
	return out
}

func mergeCategoriesAndSubs(presetJSON string, facets domain.DashboardFacets) ([]string, map[string][]string) {
	var presetMap map[string][]string
	_ = json.Unmarshal([]byte(discovery.NormalizePresetCategoriesJSON(presetJSON)), &presetMap)
	catSet := map[string]bool{}
	subMap := map[string]map[string]bool{}
	for c, subs := range presetMap {
		catSet[c] = true
		k := strings.ToLower(c)
		if subMap[k] == nil {
			subMap[k] = map[string]bool{}
		}
		for _, s := range subs {
			subMap[k][s] = true
		}
	}
	for _, c := range facets.Categories {
		catSet[c] = true
	}
	for cKey, subs := range facets.SubCategories {
		if subMap[cKey] == nil {
			subMap[cKey] = map[string]bool{}
		}
		for _, s := range subs {
			subMap[cKey][s] = true
		}
	}
	cats := make([]string, 0, len(catSet))
	for c := range catSet {
		if c != "" {
			cats = append(cats, c)
		}
	}
	sort.Strings(cats)

	outSubs := make(map[string][]string, len(subMap))
	for k, set := range subMap {
		list := make([]string, 0, len(set))
		for s := range set {
			if s != "" {
				list = append(list, s)
			}
		}
		sort.Strings(list)
		outSubs[k] = list
	}
	return cats, outSubs
}

func buildMemoriesView(ctx context.Context, d Deps, lang string, q url.Values, oob bool) (ssrMemoriesData, error) {
	rq := parseRecordQuery(q)
	if rq.State == "" {
		rq.State = "active"
	}
	if rq.PageSize <= 0 {
		rq.PageSize = 20
	}
	stats, err := d.Memory.GetDashboardStatsForScope(ctx, rq.Scope)
	if err != nil {
		return ssrMemoriesData{}, err
	}
	dist, _ := d.Memory.GetCategoryDistribution(ctx, rq.Scope)
	facets, err := d.Memory.GetDashboardFacets(ctx)
	if err != nil {
		return ssrMemoriesData{}, err
	}
	pageRes, err := d.Memory.QueryRecordsPage(ctx, rq)
	if err != nil {
		return ssrMemoriesData{}, err
	}
	cfg := d.Memory.GetConfigMap(ctx)
	cats, allSubMap := mergeCategoriesAndSubs(cfg[config.CfgPresetCategories], facets)

	var subList []string
	if rq.Category != "" {
		subList = allSubMap[strings.ToLower(rq.Category)]
	} else {
		seen := map[string]bool{}
		for _, list := range allSubMap {
			for _, s := range list {
				if !seen[s] {
					seen[s] = true
					subList = append(subList, s)
				}
			}
		}
		sort.Strings(subList)
	}

	var activeIDs []int64
	for _, r := range pageRes.Records {
		if r.Active {
			activeIDs = append(activeIDs, r.ID)
		}
	}

	hasCustomFilter := rq.Scope != "" || rq.SessionID != "" || rq.Account != "" ||
		rq.Category != "" || rq.SubCategory != "" || strings.TrimSpace(rq.Search) != "" ||
		(rq.State != "" && rq.State != "active")
	isFiltered := hasCustomFilter || rq.State != "all"

	scopes := facets.Scopes
	if len(scopes) == 0 {
		scopes = []string{"global", "personal"}
	}

	return ssrMemoriesData{
		Lang:             lang,
		OOB:              oob,
		ServerMode:       domain.IsServerMode(ctx),
		CanAdmin:         domain.CanAccessAdminFeatures(ctx),
		Stats:            stats,
		GeneralCount:     max(0, stats.ActiveCount-stats.PinnedCount),
		Histogram:        buildHistogramData(stats.ConfidenceBins, oob),
		Distribution:     dist,
		Query:            rq,
		HasCustomFilter:  hasCustomFilter,
		IncludePersonal:  cfg[config.CfgIncludePersonalInProject] == "1" || (cfg[config.CfgIncludePersonalInProject] == "" && discovery.EnvOrDefault("", "PRAXIS_INCLUDE_PERSONAL", "0") == "1"),
		CurrentAccount:   d.Memory.CurrentAccount(ctx),
		Scopes:           scopes,
		Sessions:         facets.Sessions,
		Accounts:         facets.Accounts,
		Categories:       cats,
		SubCategories:    subList,
		AllSubCategories: allSubMap,
		Page:             pageRes,
		PageActiveIDs:    activeIDs,
		PageNums:         buildPageNums(pageRes.Page, pageRes.TotalPages),
		PageSizes:        []int{10, 20, 50, 100},
		PageInfo:         formatPageRangeInfo(lang, pageRes.Page, pageRes.PageSize, pageRes.FilteredRecords, pageRes.TotalRecords, isFiltered, "기억", "memories", "memories"),
		HighlightTerms:   extractHighlightTerms(rq.Search),
	}, nil
}
