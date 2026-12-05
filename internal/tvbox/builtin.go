package tvbox

import "strings"

const (
	// BuiltinCineFlowURL is the virtual subscription URL for the built-in
	// MacCMS JSON source pack ported from CineFlow.
	BuiltinCineFlowURL = "builtin://cineflow"
	// BuiltinCineFlowName is the default display name when adding the pack.
	BuiltinCineFlowName = "CineFlow 内置源"
)

type builtinSiteSpec struct {
	key  string
	name string
	api  string
}

// cineFlowSpecs mirrors CineFlow's RESOURCE_SOURCES (electron/main.cjs) and
// EXTRA_BUILTIN_SOURCES (electron/source-compat.cjs).
var cineFlowSpecs = []builtinSiteSpec{
	{key: "zy360", name: "360资源", api: "https://360zy.com/api.php/provide/vod"},
	{key: "zuid", name: "最大资源", api: "https://api.zuidapi.com/api.php/provide/vod"},
	{key: "ruyi", name: "如意资源", api: "https://cj.rycjapi.com/api.php/provide/vod"},
	{key: "aqyzy", name: "爱奇艺资源", api: "https://iqiyizyapi.com/api.php/provide/vod/"},
	{key: "myzy", name: "猫眼资源", api: "https://api.maoyanapi.top/api.php/provide/vod/"},
	{key: "dyttzy", name: "电影天堂", api: "http://caiji.dyttzyapi.com/api.php/provide/vod"},
	{key: "ffzy", name: "非凡资源", api: "http://ffzy5.tv/api.php/provide/vod"},
	{key: "wujin", name: "无尽资源", api: "https://api.wujinapi.me/api.php/provide/vod"},
	{key: "bfzy", name: "暴风资源", api: "https://bfzyapi.com/api.php/provide/vod"},
	{key: "lzi", name: "量子资源", api: "https://cj.lziapi.com/api.php/provide/vod"},
	{key: "1080zyk", name: "1080资源", api: "https://api.1080zyku.com/inc/apijson.php/"},
}

// BuiltinCineFlowSites returns a fresh slice of CineFlow's 11 built-in
// MacCMS JSON VOD sources.
func BuiltinCineFlowSites() []Site {
	sites := make([]Site, len(cineFlowSpecs))
	for i, spec := range cineFlowSpecs {
		sites[i] = Site{
			Key:         spec.key,
			Name:        spec.name,
			Type:        SiteCMSJSON,
			API:         spec.api,
			Searchable:  1,
			QuickSearch: 1,
			Filterable:  1,
			Changeable:  1,
		}
	}
	return sites
}

// BuiltinCineFlowConfig builds the LoadedConfig for BuiltinCineFlowURL.
func BuiltinCineFlowConfig() *LoadedConfig {
	sites := BuiltinCineFlowSites()
	return &LoadedConfig{
		SourceURL: BuiltinCineFlowURL,
		Sites:     sites,
		Diag: LoadDiagnostics{
			TotalSites:     len(sites),
			SupportedSites: len(sites),
		},
	}
}

// IsBuiltinCineFlowURL reports whether raw refers to the built-in CineFlow pack.
func IsBuiltinCineFlowURL(raw string) bool {
	return strings.EqualFold(strings.TrimSpace(raw), BuiltinCineFlowURL)
}
