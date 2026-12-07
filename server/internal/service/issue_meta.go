package service

import (
	"errors"
	"time"

	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

func (s *IssueService) ReplaceChecklist(issueID, userID string, req ReplaceIssueChecklistRequest, actor string) (*IssueInternalMetaResponse, error) {
	issue, err := s.issueRepo.FindByID(issueID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.ErrIssueNotFound
		}
		return nil, errs.ErrInternal
	}

	if _, err := s.projectRepo.FindByID(issue.ProjectID, userID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.ErrProjectNotFound
		}
		return nil, errs.ErrNotOwner
	}

	items, snapshot, err := buildChecklistSnapshot(issueID, userID, req.Items)
	if err != nil {
		return nil, errs.ErrInvalidParams
	}

	now := time.Now().UTC()
	// meta 的读取移进事务（INT-247）：只 upsert checklist 相关列——不会把
	// 读到的旧 workflow_status/started_at/completed_at 写回，与
	// UpdateInternalMeta 交错时不再互相覆盖。
	var meta *model.IssueInternalMeta
	if err := s.checklistRepo.Transaction(func(tx *gorm.DB) error {
		loaded, err := s.internalMetaRepo.GetTx(tx, issue.ID)
		if err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			loaded = &model.IssueInternalMeta{
				IssueID:   issue.ID,
				CreatedAt: now,
			}
		}
		loaded.ProgressPercent = snapshot.ProgressPercent
		loaded.ChecklistTotal = snapshot.Total
		loaded.ChecklistDone = snapshot.Done
		loaded.UpdatedByUserID = userID
		loaded.UpdatedAt = now
		if len(items) == 0 {
			loaded.ChecklistUpdatedAt = nil
		} else {
			value := now
			loaded.ChecklistUpdatedAt = &value
		}
		meta = loaded

		if err := s.checklistRepo.ReplaceForIssueTx(tx, issue.ID, items); err != nil {
			return err
		}
		return s.internalMetaRepo.UpsertChecklistTx(tx, meta)
	}); err != nil {
		return nil, errs.ErrInternal
	}

	s.logger.With(zap.String("user_id", userID)).Info("issue checklist replaced",
		zap.String("action", "replace_checklist"),
		zap.String("issue_id", issueID),
		zap.String("user_id", userID),
		zap.String("actor", actor),
	)
	return s.toIssueInternalMetaResponse(issue.ProjectID, meta, items, nil), nil
}

func (s *IssueService) UpdateInternalMeta(issueID, userID string, workflowStatus model.IssueWorkflowStatus, actor string) (*IssueInternalMetaResponse, error) {
	if !model.IsValidIssueWorkflowStatus(workflowStatus) {
		return nil, errs.ErrInvalidParams
	}

	issue, err := s.issueRepo.FindByID(issueID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.ErrIssueNotFound
		}
		return nil, errs.ErrInternal
	}

	if _, err := s.projectRepo.FindByID(issue.ProjectID, userID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.ErrProjectNotFound
		}
		return nil, errs.ErrNotOwner
	}

	now := time.Now().UTC()
	// meta 的读取移进事务（INT-247）：读与写取到同一份现状，且只 upsert
	// workflow 相关列——不会把读到的旧 checklist 进度/标签写回，与
	// ReplaceChecklist 交错时不再互相覆盖。
	var meta *model.IssueInternalMeta
	if err := s.issueRepo.Transaction(func(tx *gorm.DB) error {
		loaded, err := s.internalMetaRepo.GetTx(tx, issue.ID)
		if err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			loaded = &model.IssueInternalMeta{
				IssueID:   issue.ID,
				CreatedAt: now,
			}
		}
		loaded.WorkflowStatus = workflowStatus
		loaded.UpdatedByUserID = userID
		loaded.UpdatedAt = now
		applyExplicitWorkflowStatus(loaded, workflowStatus, now)
		meta = loaded

		if err := s.internalMetaRepo.UpsertWorkflowTx(tx, meta); err != nil {
			return err
		}
		if workflowStatus == model.IssueWorkflowStatusInProgress || workflowStatus == model.IssueWorkflowStatusDone {
			if err := s.recRepo.DeleteTx(tx, issue.ID); err != nil {
				return err
			}
		}
		if err := s.issueRepo.TouchUpdatedAt(tx, issue.ID, now); err != nil {
			return err
		}
		return nil
	}); err != nil {
		return nil, errs.ErrInternal
	}

	s.logger.With(zap.String("user_id", userID)).Info("issue internal meta updated",
		zap.String("action", "update_internal_meta"),
		zap.String("issue_id", issueID),
		zap.String("user_id", userID),
		zap.String("actor", actor),
		zap.String("workflow_status", string(workflowStatus)),
	)
	return s.toIssueInternalMetaResponse(issue.ProjectID, meta, nil, nil), nil
}

// BatchUpdateInternalMeta 按 issue_id 批量更新 workflow_status，供跨项目持有 UUID 的代理一次提交多条。
// 每条独立成败，部分失败计入 failures 不中断整批；items 为空或超过上限时整体报错。
func (s *IssueService) BatchUpdateInternalMeta(userID string, items []BatchUpdateInternalMetaItem, actor string) (*BatchCloseDoneIssuesResponse, error) {
	start := time.Now()
	if len(items) == 0 || len(items) > batchCloseDoneMaxIssues {
		return nil, errs.ErrInvalidParams
	}

	resp := &BatchCloseDoneIssuesResponse{
		Total:    int64(len(items)),
		Failures: make([]BatchCloseDoneIssueFailure, 0),
	}

	for _, item := range items {
		var updateErr error
		if item.WorkflowStatus == nil {
			updateErr = errs.ErrInvalidParams
		} else {
			_, updateErr = s.UpdateInternalMeta(item.IssueId, userID, *item.WorkflowStatus, actor)
		}
		if updateErr != nil {
			msg := updateErr.Error()
			var appErr *errs.AppError
			if errors.As(updateErr, &appErr) {
				msg = appErr.Message
			}
			// 与批量关闭共用 appendBatchFailureEntry：达到上限后每类新文案各
			// 保留一条样例，与共享契约 IssueBatchResult.failures 的描述一致
			// （INT-185 R7）。
			appendBatchFailureEntry(resp, BatchCloseDoneIssueFailure{
				Id:    item.IssueId,
				Error: msg,
			})
			continue
		}
		resp.Succeeded++
	}

	resp.ElapsedMs = time.Since(start).Milliseconds()
	s.logger.With(zap.String("user_id", userID)).Info("batch update internal meta",
		zap.String("action", "batch_update_internal_meta"),
		zap.String("user_id", userID),
		zap.String("actor", actor),
		zap.Int64("total", resp.Total),
		zap.Int("succeeded", resp.Succeeded),
		zap.Int("failed", resp.Failed),
		zap.Int64("elapsed_ms", resp.ElapsedMs),
	)
	return resp, nil
}
