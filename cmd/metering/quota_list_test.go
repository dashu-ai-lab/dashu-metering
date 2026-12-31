package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
	"github.com/dashu-ai-lab/dashu-metering/internal/transport"
)

type cmdRevisionFake struct {
	revision string
	err      error
	calls    int
}

func (f *cmdRevisionFake) Revision(context.Context, application.Caller,
	application.Scope) (string, error) {
	f.calls++
	return f.revision, f.err
}

// cmdRevisionShift 模拟第一页返回后可见范围缩小导致的权限修订变化。
type cmdRevisionShift struct{ calls int }

func (f *cmdRevisionShift) Revision(context.Context, application.Caller,
	application.Scope) (string, error) {
	f.calls++
	if f.calls == 1 {
		return "rev-1", nil
	}
	return "rev-2", nil
}

type cmdAccountFake struct {
	items   []application.QuotaItem
	more    bool
	summary string
	err     error
	pages   int
	offset  int
}

func (f *cmdAccountFake) Summary(context.Context, application.Scope,
	application.QuotaListFilters) (string, error) {
	return f.summary, f.err
}

func (f *cmdAccountFake) Page(_ context.Context, _ application.Scope,
	_ application.QuotaListFilters, offset int) ([]application.QuotaItem, bool, error) {
	f.pages++
	f.offset = offset
	return f.items, f.more, nil
}

func cmdListServiceCall(service transport.QuotaService, query url.Values) transport.QuotaResult {
	return service(context.Background(), cmdQuotaCaller(), "", nil, http.Header{}, query)
}

// 列表服务把查询交给用例，并把稳定排序项与下一页游标映射为 QuotaList。
func TestQuotaListServiceCursorAndMapping(t *testing.T) {
	authority := &cmdRevisionFake{revision: "rev-1"}
	reader := &cmdAccountFake{summary: "1:100", more: true,
		items: []application.QuotaItem{{ID: "account-1",
			Scope: application.QuotaScopeRef{ProjectRef: "p-1"}, SubjectRef: "e-1",
			Unit: "amount", PeriodStart: "2026-12-20T00:00:00Z",
			PeriodEnd: "2026-12-21T00:00:00Z", Limit: "100"}}}
	service := quotaListService(authority, reader)
	query := url.Values{"limit": {"1"}}
	result := cmdListServiceCall(service, query)
	if result.Code != specconst.CodeSuccess || result.Status != specconst.StatusOK {
		t.Fatalf("result=%+v", result)
	}
	list, ok := result.Data.(transport.QuotaList)
	if !ok || len(list.Items) != 1 || list.NextCursor == nil ||
		list.Items[0].Scope.ProjectRef != "p-1" || list.Items[0].Limit != "100" {
		t.Fatalf("list=%+v ok=%v", result.Data, ok)
	}
	if authority.calls != 2 || reader.pages != 1 || reader.offset != 0 {
		t.Fatalf("authority=%d pages=%d offset=%d", authority.calls, reader.pages, reader.offset)
	}
	query.Set("cursor", *list.NextCursor)
	next := cmdListServiceCall(service, query)
	if next.Code != specconst.CodeSuccess || reader.offset != 1 {
		t.Fatalf("next=%+v offset=%d", next, reader.offset)
	}
}

// 在线判权修订端口不可用或返回不确定结论时按 503002 失败关闭，不返回空列表。
func TestQuotaListServiceAuthorityDown(t *testing.T) {
	for _, tc := range []struct {
		name      string
		authority application.AuthorityRevisionReader
	}{
		{"missing authority", nil},
		{"authority error", &cmdRevisionFake{err: errors.New("down")}},
		{"uncertain revision", &cmdRevisionFake{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &cmdAccountFake{summary: "0:0"}
			result := cmdListServiceCall(quotaListService(tc.authority, reader), nil)
			if result.Code != specconst.CodePolicy || result.Data != nil ||
				result.Status != 0 || reader.pages != 0 {
				t.Fatalf("result=%+v pages=%d", result, reader.pages)
			}
		})
	}
}

// 权限修订变化经服务层如实映射为 409001，不把降级前的账户项带入响应。
func TestQuotaListServiceRevisionChanged(t *testing.T) {
	reader := &cmdAccountFake{summary: "1:100"}
	service := quotaListService(&cmdRevisionShift{}, reader)
	result := cmdListServiceCall(service, url.Values{"limit": {"1"}})
	if result.Code != specconst.CodeConflict || result.Data != nil {
		t.Fatalf("result=%+v", result)
	}
}
