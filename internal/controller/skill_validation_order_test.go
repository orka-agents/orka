package controller

import (
	"fmt"
	"strings"
	"testing"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestValidateSkillNamesTheSameInvalidPathEveryTime(t *testing.T) {
	t.Parallel()
	skill := &corev1alpha1.Skill{Spec: corev1alpha1.SkillSpec{
		Description: "Review code",
		Content: corev1alpha1.SkillContent{
			Inline: "Check correctness.",
			Files:  map[string]string{"/a": "", "/b": "", "/c": "", "/d": "", "/e": "", "/f": ""},
		},
	}}
	for range 50 {
		if err := (&SkillReconciler{}).validateSkill(skill); err == nil || !strings.Contains(err.Error(), `"/a"`) {
			t.Fatalf("validateSkill() error = %v, want the first invalid path in order", err)
		}
	}
}

func TestValidateSkillBoundsTheInvalidPathItNames(t *testing.T) {
	t.Parallel()
	skill := &corev1alpha1.Skill{Spec: corev1alpha1.SkillSpec{
		Description: "long path",
		Content:     corev1alpha1.SkillContent{Inline: "body", Files: map[string]string{"/" + strings.Repeat("a", 40_000): ""}},
	}}
	err := (&SkillReconciler{}).validateSkill(skill)
	if err == nil || len(err.Error()) > 2048 {
		t.Fatalf("validateSkill() error = %d bytes, want one that fits a status condition", len(fmt.Sprint(err)))
	}
}
