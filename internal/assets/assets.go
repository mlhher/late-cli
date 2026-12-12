package assets

import "embed"

//go:embed prompts/*.md subagents/*.md
var PromptsFS embed.FS
