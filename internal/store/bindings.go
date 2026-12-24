package store

import (
	"context"
	"database/sql"
)

// replaceMappingModels 全量替换某标准名绑定的模型实体，sort_order 按传入顺序从 0 递增。
// 传入的重复 model_id 去重后插入，约束错误统一翻译为领域错误。
func replaceMappingModels(ctx context.Context, tx *sql.Tx, mappingID int64, modelIDs []int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM model_mapping_models WHERE mapping_id=?`, mappingID); err != nil {
		return err
	}
	seen := make(map[int64]bool, len(modelIDs))
	order := 0
	for _, id := range modelIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO model_mapping_models (mapping_id, model_id, sort_order) VALUES (?, ?, ?)`,
			mappingID, id, order); err != nil {
			return classifyConstraintErr(err)
		}
		order++
	}
	return nil
}

// replaceModelMappings 全量替换某模型实体绑定的标准名：
// 已绑定的标准名保留其原有 sort_order（不打乱该映射已调好的顺序），
// 新绑定的追加到对应映射的末尾（MAX(sort_order)+1，空映射从 0 开始）。
func replaceModelMappings(ctx context.Context, tx *sql.Tx, modelID int64, mappingIDs []int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT mapping_id FROM model_mapping_models WHERE model_id=?`, modelID)
	if err != nil {
		return err
	}
	existing := map[int64]bool{}
	for rows.Next() {
		var mappingID int64
		if err := rows.Scan(&mappingID); err != nil {
			rows.Close()
			return err
		}
		existing[mappingID] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	seen := make(map[int64]bool, len(mappingIDs))
	targets := make([]int64, 0, len(mappingIDs))
	for _, id := range mappingIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		targets = append(targets, id)
	}
	for mappingID := range existing {
		if seen[mappingID] {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM model_mapping_models WHERE mapping_id=? AND model_id=?`, mappingID, modelID); err != nil {
			return err
		}
	}
	for _, mappingID := range targets {
		if existing[mappingID] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO model_mapping_models (mapping_id, model_id, sort_order)
			VALUES (?, ?, COALESCE((SELECT MAX(sort_order)+1 FROM model_mapping_models WHERE mapping_id=?), 0))`,
			mappingID, modelID, mappingID); err != nil {
			return classifyConstraintErr(err)
		}
	}
	return nil
}
