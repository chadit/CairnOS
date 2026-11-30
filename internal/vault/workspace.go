package vault

// projectTagPrefix is the tag convention a project filter rides on. The vault
// stores no separate project column; a project is the tag
// "project:finance-app", so Query.Project narrows by that synthesized tag. One
// table, one filter mechanism.
const projectTagPrefix = "project:"

// projectTag renders a project name as its tag. An empty project yields the
// empty string so callers can skip the filter.
func projectTag(project string) string {
	if project == "" {
		return ""
	}

	return projectTagPrefix + project
}
