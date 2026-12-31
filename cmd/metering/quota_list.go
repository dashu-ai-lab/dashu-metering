package main

import (
	"context"
	"net/http"
	"net/url"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
	"github.com/dashu-ai-lab/dashu-metering/internal/transport"
)

// quotaListService 把已校验查询交给用例；验权修订与可见汇总由用例前后复核。
// 在线判权修订端口未装配时按 503002 失败关闭，不以缓存快照或空列表代替。
func quotaListService(authority application.AuthorityRevisionReader,
	reader application.QuotaAccountReader) transport.QuotaService {
	return func(ctx context.Context, caller application.Caller, _ string, _ []byte,
		_ http.Header, query url.Values) transport.QuotaResult {
		filters, err := application.ParseQuotaFilters(query)
		if err != nil {
			return quotaChangeFailure(err)
		}
		page, err := application.ListQuotaAccounts(ctx, authority, reader, caller,
			filters, query.Get("cursor"))
		if err != nil {
			return quotaChangeFailure(err)
		}
		items := make([]transport.Quota, 0, len(page.Items))
		for _, item := range page.Items {
			items = append(items, transport.Quota{ID: item.ID,
				Scope:      transport.Scope{ProjectRef: item.Scope.ProjectRef},
				SubjectRef: item.SubjectRef, Unit: item.Unit,
				PeriodStart: item.PeriodStart, PeriodEnd: item.PeriodEnd, Limit: item.Limit})
		}
		return transport.QuotaResult{Data: transport.QuotaList{Items: items,
			NextCursor: page.NextCursor}, Status: specconst.StatusOK}
	}
}
