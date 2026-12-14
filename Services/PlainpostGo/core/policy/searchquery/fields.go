package searchquery

// Field is a search field the grammar knows: its canonical name and the aliases that resolve to it. The apps keep
// the help text (value syntax, description, examples) in Swift's MailSearchFieldRegistry, for the MCP and agent
// guides; its names and aliases must stay these.
type Field struct {
	Name    string
	Aliases []string
}

var fields = []Field{
	{Name: "from"},
	{Name: "to"},
	{Name: "cc"},
	{Name: "bcc"},
	{Name: "participants", Aliases: []string{"participant"}},
	{Name: "subject"},
	{Name: "filename", Aliases: []string{"attachment"}},
	{Name: "has"},
	{Name: "with"},
	{Name: "is"},
	{Name: "in"},
	{Name: "mailbox"},
	{Name: "since"},
	{Name: "after"},
	{Name: "before"},
	{Name: "on"},
	{Name: "date"},
}

// Fields is the field registry in the order the guides list it.
func Fields() []Field {
	result := make([]Field, len(fields))
	for i, field := range fields {
		result[i] = Field{Name: field.Name, Aliases: append([]string(nil), field.Aliases...)}
	}
	return result
}

// CanonicalField resolves a field name or alias, case-insensitively (MailSearchFieldRegistry.canonicalName).
func CanonicalField(candidate string) (string, bool) {
	folded := fold(candidate)
	for _, field := range fields {
		if field.Name == folded {
			return field.Name, true
		}
		for _, alias := range field.Aliases {
			if alias == folded {
				return field.Name, true
			}
		}
	}
	return "", false
}
