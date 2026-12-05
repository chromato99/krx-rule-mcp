package main

import (
	"fmt"
	"slices"

	searchindex "github.com/chromato99/krx-rule-mcp/internal/index"
	"github.com/chromato99/krx-rule-mcp/internal/model"
)

// Pin the corpus, not the index: another embedding profile may serve the same
// approved text. Promote this pin with the verified bundled corpus and index.
const approvedCorpusRelease = "cf66ec7e4c10eefc3127960dd8e85cf68ffca8aaad86309c35660efb608d6282"

// Indexing and evaluation can stage a candidate. Only the server exposes it to
// clients, so enforce the release policy before starting either transport.
func validateServingCorpus(repo *searchindex.Repository) error {
	if repo.CorpusReleaseHash != approvedCorpusRelease {
		return fmt.Errorf("loaded corpus release %s does not match approved corpus release %s", repo.CorpusReleaseHash, approvedCorpusRelease)
	}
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
