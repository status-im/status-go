package protocol

func (db *sqlitePersistence) CollapsedCommunityCategories() ([]CollapsedCommunityCategory, error) {
	var categories []CollapsedCommunityCategory

	rows, err := db.db.Query(`
  SELECT
    community_id,
    category_id
  FROM
    collapsed_community_categories
  `)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var c CollapsedCommunityCategory
		err = rows.Scan(
			&c.CommunityID,
			&c.CategoryID,
		)
		if err != nil {
			return nil, err
		}
		categories = append(categories, c)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}
	return categories, nil
}
