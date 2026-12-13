package sources

// Shared score constants for package-registry sources (crates.io, npm,
// Packagist, pkg.go.dev, RubyGems, NuGet, Hex.pm). All registries use the same
// descending-score scheme so results interleave fairly in the sort-by-score
// merge: top package = registryTopScore, declining by registryScoreStep per
// position, floored at registryMinScore.
//
// Registry pages rank just below GitHub repos (0.5→0.1) and above SERP
// results (RRF ~0.01-0.05): a registry page is less directly useful than a
// repo for exploration, but more targeted than broad-web SERP.
const (
	registryTopScore  = 0.45
	registryScoreStep = 0.03
	registryMinScore  = 0.15
)

// registryPerSource is the default per-source result cap. With 11 code sources
// (SO + GitHub repos + Context7 + 7 registries + GitLab), 5 per source keeps
// the merged payload within the rawSearchMaxResults (100) cap while giving
// each source enough surface to be useful.
const registryPerSource = 5
