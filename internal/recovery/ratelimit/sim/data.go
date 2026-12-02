package sim

// Service is one service of the api repository: a deploy.yml and the functions
// (lambda-config.yml files) under it.
type Service struct {
	Path      string
	Functions int
}

// APIServices is the size of every deployable service of the api repository,
// counted READ-ONLY with git ls-files at commit fa94ec0e4c (main): the number of
// lambda-config.yml files under each directory that has a deploy.yml (services/*
// and projects/*/cmd/**; the nearest deploy.yml owns a file). 71 services, 685
// functions (684 files; services/private/sessions has none and is counted as 1
// so every service deploys something). The median is 5, the largest are services/admins
// (76) and projects/main-api/cmd/main-api (67).
var APIServices = []Service{
	{Path: "projects/game-engine/cmd/admin", Functions: 8},
	{Path: "projects/game-engine/cmd/audiences", Functions: 5},
	{Path: "projects/game-engine/cmd/games", Functions: 11},
	{Path: "projects/game-engine/cmd/osb/admin", Functions: 15},
	{Path: "projects/game-engine/cmd/osb/booster-promotions", Functions: 1},
	{Path: "projects/game-engine/cmd/osb/config", Functions: 2},
	{Path: "projects/game-engine/cmd/osb/free-tickets", Functions: 6},
	{Path: "projects/game-engine/cmd/osb/games", Functions: 1},
	{Path: "projects/game-engine/cmd/osb/markets", Functions: 4},
	{Path: "projects/game-engine/cmd/osb/scores", Functions: 3},
	{Path: "projects/game-engine/cmd/osb/selections", Functions: 35},
	{Path: "projects/game-engine/cmd/osb/tickets", Functions: 37},
	{Path: "projects/game-engine/cmd/utils", Functions: 1},
	{Path: "projects/main-api/cmd/cognito-triggers", Functions: 5},
	{Path: "projects/main-api/cmd/fraud", Functions: 15},
	{Path: "projects/main-api/cmd/kyc", Functions: 42},
	{Path: "projects/main-api/cmd/main-api", Functions: 67},
	{Path: "projects/main-api/cmd/notification-engine-v2", Functions: 9},
	{Path: "projects/main-api/cmd/osb/mtickets", Functions: 4},
	{Path: "projects/main-api/cmd/payments", Functions: 40},
	{Path: "projects/main-api/cmd/user-preferences", Functions: 15},
	{Path: "services/addresses", Functions: 1},
	{Path: "services/admins", Functions: 76},
	{Path: "services/admins-igaming", Functions: 8},
	{Path: "services/admins-loyalty", Functions: 13},
	{Path: "services/agents", Functions: 5},
	{Path: "services/app-sync", Functions: 12},
	{Path: "services/betradar-mts", Functions: 14},
	{Path: "services/betradar-uof", Functions: 7},
	{Path: "services/bets", Functions: 1},
	{Path: "services/betsettlements", Functions: 1},
	{Path: "services/bff", Functions: 16},
	{Path: "services/booster-promotions", Functions: 2},
	{Path: "services/cache-management", Functions: 4},
	{Path: "services/carts", Functions: 6},
	{Path: "services/catalog", Functions: 12},
	{Path: "services/coupons", Functions: 7},
	{Path: "services/documents", Functions: 3},
	{Path: "services/early-cashout", Functions: 12},
	{Path: "services/games-v2", Functions: 3},
	{Path: "services/gamestats", Functions: 14},
	{Path: "services/igaming", Functions: 12},
	{Path: "services/igaming-bff", Functions: 3},
	{Path: "services/igaming-live", Functions: 2},
	{Path: "services/impedidos", Functions: 4},
	{Path: "services/live-stats", Functions: 2},
	{Path: "services/locations", Functions: 1},
	{Path: "services/loyalty", Functions: 13},
	{Path: "services/loyalty-bff", Functions: 8},
	{Path: "services/manual-attributions", Functions: 1},
	{Path: "services/mcp", Functions: 2},
	{Path: "services/paymentmethods", Functions: 2},
	{Path: "services/payments", Functions: 2},
	{Path: "services/platform-test", Functions: 4},
	{Path: "services/players-v2", Functions: 6},
	{Path: "services/private/sessions", Functions: 1},
	{Path: "services/promos", Functions: 8},
	{Path: "services/recommendations", Functions: 2},
	{Path: "services/search", Functions: 10},
	{Path: "services/seasons", Functions: 4},
	{Path: "services/selections", Functions: 2},
	{Path: "services/sessions", Functions: 10},
	{Path: "services/softswiss", Functions: 5},
	{Path: "services/suggested-parlays", Functions: 4},
	{Path: "services/tickets", Functions: 8},
	{Path: "services/tickets-bff", Functions: 4},
	{Path: "services/user-financials", Functions: 3},
	{Path: "services/users-br-migration", Functions: 7},
	{Path: "services/userscore", Functions: 2},
	{Path: "services/usertracking", Functions: 2},
	{Path: "services/verifications", Functions: 8},
}
