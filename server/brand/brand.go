// Package brand holds the product name and website shown to people. Email, notifications, error messages and
// human-facing pages all take them from here, so a rename only touches this file.
// Deployment URLs (API, app, MCP, OIDC, box domain) are deployment settings in internal/config, not here.
// Internal identifiers (app id, plugins, SSM, AWS resources, psbx_ prefixes, headers) are not names people see;
// they keep using parallelsandbox and psbx.
package brand

import "github.com/parallel-preview/parallelpreview/server/lang"

const (
	// Name is the product name, used for English, Japanese, Korean and Vietnamese.
	Name = "ParallelPreview"
	// NameZhHant is the product name in Traditional Chinese.
	NameZhHant = "平行驗收"
	// SiteURL is the website and docs, without a trailing slash; docs live at <SiteURL>/docs/ (Traditional Chinese)
	// and <SiteURL>/<language>/docs/.
	SiteURL = "https://parallelpreview.com"
	// MCPName is the MCP server name (serverInfo.name in the initialize reply) and the server name the docs tell people
	// to configure in their client; it must not contain spaces.
	MCPName = "parallelpreview"
	// AdapterPackage is the npm package of the local stdio adapter (npx -y parallelpreview-mcp); instructions and
	// error messages for the AI take it from here.
	AdapterPackage = "parallelpreview-mcp"
	// AndroidAppURL is the phone app's Google Play page (the app id is still the internal code name). There is no
	// iPhone link until the app is on the App Store.
	AndroidAppURL = "https://play.google.com/store/apps/details?id=com.parallelsandbox.app"
	// AppSignInCredits is the credits granted on the first sign-in in the phone app (the member service's task reward
	// parallelsandbox_app_login, once per account).
	AppSignInCredits = 500
)

// NameFor returns the product name shown to people in this language: the Chinese name for Traditional Chinese,
// the English name otherwise.
func NameFor(language string) string {
	if language == lang.ZhHant {
		return NameZhHant
	}
	return Name
}
