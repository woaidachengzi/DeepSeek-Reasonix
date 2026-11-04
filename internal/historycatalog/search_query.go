package historycatalog

const historySearchCandidateFields = `d.id,d.source_path,s.root,s.source,s.scope,
	s.workspace_root,s.content_digest,d.message_index,d.part_index,d.role,d.kind,d.tool_name,
	s.custom_title,s.topic_title,s.last_activity_at`

const historySearchMatches = ` FROM history_fts JOIN history_documents d ON d.id=history_fts.rowid
	JOIN history_sources s ON s.path=d.source_path WHERE `

func historySearchQuery(where string, args []any, after *SearchCursor, limit int) (string, []any) {
	if after == nil {
		return `SELECT ` + historySearchCandidateFields + `,bm25(history_fts)` + historySearchMatches + where +
			` ORDER BY bm25(history_fts),d.source_path,d.message_index,d.part_index,d.id LIMIT ?`, append(args, limit)
	}
	// Compute BM25 once per match but carry only ordering keys into the cursor
	// filter. Fetch titles and other result metadata only for the chosen page.
	query := `WITH ranked AS MATERIALIZED (
		SELECT d.id,d.source_path,d.message_index,d.part_index,bm25(history_fts) AS match_rank` + historySearchMatches + where + `
	), page AS MATERIALIZED (
		SELECT id,match_rank FROM ranked
		WHERE (match_rank,source_path,message_index,part_index,id)>(?,?,?,?,?)
		ORDER BY match_rank,source_path,message_index,part_index,id LIMIT ?
	)
	SELECT ` + historySearchCandidateFields + `,p.match_rank FROM page p
	JOIN history_documents d ON d.id=p.id JOIN history_sources s ON s.path=d.source_path
	ORDER BY p.match_rank,d.source_path,d.message_index,d.part_index,d.id`
	return query, append(args, after.Rank, after.SessionPath, after.MessageIndex, after.PartIndex, after.RowID, limit)
}
