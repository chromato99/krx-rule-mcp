package main

import (
	"fmt"
	"slices"

	searchindex "github.com/chromato99/krx-rule-mcp/internal/index"
	"github.com/chromato99/krx-rule-mcp/internal/model"
)

func validateServingCorpus(repo *searchindex.Repository) error {
	const stale = "stale_due_to_refresh_failure"
	for _, doc := range repo.Documents {
		// The loader verified the listing/response pair when it read the POST
		// record. Unlike English PDFs and notices, a Korean rule must have one.
		if doc.DocumentType == model.DocumentTypeRule && doc.Language == model.LanguageKorean && doc.SourceRequest.StateHistoryID == "" {
			return fmt.Errorf("Korean rule %q has no verified edition", doc.ID)
		}
		if slices.Contains(doc.QualityCodes, stale) {
			return fmt.Errorf("document %q retained after a failed refresh", doc.ID)
		}
		for _, att := range doc.Attachments {
			if slices.Contains(att.QualityCodes, stale) {
				return fmt.Errorf("attachment %q of document %q retained after a failed refresh", att.ID, doc.ID)
			}
		}
	}
	return nil
}
