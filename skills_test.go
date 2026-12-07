package main

import (
	"strings"
	"testing"
)

func TestComposeSystemPromptIncludesSkillInstructions(t *testing.T) {
	got, err := composeSystemPrompt(PromptTemplate{
		System: "Base chat instructions.",
		Skills: []string{"markdown-mermaid"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Base chat instructions.",
		"# Markdown and Mermaid",
		"pie showData",
		`"Category A" : 25`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("composed prompt missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "name: markdown-mermaid") {
		t.Errorf("SKILL.md front matter leaked into the model prompt:\n%s", got)
	}
}

func TestComposeSystemPromptRejectsUnknownSkill(t *testing.T) {
	if _, err := composeSystemPrompt(PromptTemplate{Skills: []string{"missing-skill"}}); err == nil {
		t.Fatal("unknown configured skill should fail explicitly")
	}
	if _, err := composeSystemPrompt(PromptTemplate{Skills: []string{"../config"}}); err == nil {
		t.Fatal("invalid skill path should fail")
	}
}

func TestGatewayConfigLoadsMarkdownMermaidSkill(t *testing.T) {
	cfg, err := loadGatewayConfig("config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range []string{"rag_chat", "markdown_summary", "doc_edit"} {
		found := false
		for _, name := range cfg.Prompts[task].Skills {
			if name == "markdown-mermaid" {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("task %q does not enable markdown-mermaid", task)
		}
	}
}
