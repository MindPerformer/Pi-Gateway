package gemini

const (
	ProviderID = "gemini"
	Endpoint   = "https://generativelanguage.googleapis.com/v1beta/interactions:createPerUserQuota"
)

// ModelIDs are the bare IDs advertised by the AI Ultra plan adapter.
func ModelIDs() []string {
	catalog := Catalog()
	ids := make([]string, len(catalog))
	for i, m := range catalog {
		ids[i] = m.ID
	}
	return ids
}

func HasModel(id string) bool {
	for _, model := range Catalog() {
		if model.ID == id {
			return true
		}
	}
	return false
}
