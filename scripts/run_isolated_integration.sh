#!/bin/sh
# 04 §3.1 可重复执行的隔离联调入口；不自动建账号、不跨域直写业务表、不伪造成功。
# 缺外部授权／真实网关证据／权威环境时输出精确阻塞清单、已完成步骤与所需条件。
set -eu
cd "$(dirname "$0")/.."
exec go test -tags=integration ./internal/integration -run TestIsolatedIntegrationEntry -count=1 -v
