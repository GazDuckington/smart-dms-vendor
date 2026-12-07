package main

import (
	"embed"
	"fmt"
	"regexp"
	"strings"
)

//go:embed skills/*/SKILL.md
var promptSkills embed.FS

var promptSkillNameRE = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

func composeSystemPrompt(tpl PromptTemplate) (string, error) {
	parts := make([]string, 0, 1+len(tpl.Skills))
	if tpl.System != "" {
		parts = append(parts, tpl.System)
	}
	for _, rawName := range tpl.Skills {
		name := strings.TrimSpace(rawName)
		if !promptSkillNameRE.MatchString(name) {
			return "", fmt.Errorf("invalid prompt skill name %q", rawName)
		}
		content, err := promptSkills.ReadFile("skills/" + name + "/SKILL.md")
		if err != nil {
			return "", fmt.Errorf("load prompt skill %q: %w", name, err)
		}
		body, err := skillInstructions(string(content))
		if err != nil {
			return "", fmt.Errorf("prompt skill %q: %w", name, err)
		}
		parts = append(parts, body)
	}
	return strings.Join(parts, "\n\n"), nil
}

func skillInstructions(content string) (string, error) {
	if !strings.HasPrefix(content, "---\n") {
		body := strings.TrimSpace(content)
		if body == "" {
			return "", fmt.Errorf("skill instructions are empty")
		}
		return body, nil
	}
	frontMatter := strings.TrimPrefix(content, "---\n")
	end := strings.Index(frontMatter, "\n---")
	if end < 0 {
		return "", fmt.Errorf("unterminated SKILL.md front matter")
	}
	body := strings.TrimSpace(frontMatter[end+4:])
	if body == "" {
		return "", fmt.Errorf("skill instructions are empty")
	}
	return body, nil
}

func validatePromptSkills(cfg *Config) error {
	for task, tpl := range cfg.Prompts {
		if _, err := composeSystemPrompt(tpl); err != nil {
			return fmt.Errorf("config: prompt %q: %w", task, err)
		}
	}
	return nil
}
