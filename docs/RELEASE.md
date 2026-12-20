# ghc-proxy-go 发布与回滚

按 [PLAN §10](PLAN-v1.md#10-发布与回滚) 在仓库根目录操作。示例为首次发布 `v0.1.0`，需要 PowerShell 7.4+、Go 1.27、Git 和已获仓库授权的 GitHub CLI。任一步失败即停止。

## macOS 与 Linux

当前公开仓库为 `CapSOSkw/ghc-proxy-go`。以下示例使用 Bash、Go 1.27、Git、tar、gzip、zip、GitHub CLI 以及 sha256sum 或 shasum。发布前核对远端及分支，完成测试、审查和批准。首次发布使用 `v0.1.0`，后续递增版本。试包可使用 `./scripts/build-release.sh --allow-dirty v0.1.0 路径`，不要上传试包。

```sh
set -eu
version=v0.1.0
go vet ./...
GHC_E2E=1 go test -race -count=1 ./...
git push origin main
git tag "$version"
./scripts/build-release.sh "$version"
go run ./tools/verifybin -version "$version" dist
git push origin "refs/tags/$version"
gh release create "$version" dist/* --verify-tag --title "$version" --notes-file "$notes"
download=$(mktemp -d)
gh release download "$version" --dir "$download"
cmp dist/SHA256SUMS.txt "$download/SHA256SUMS.txt"
go run ./tools/verifybin -version "$version" "$download"
```

提前将 `notes` 设为仓库外的发布说明文件。每次构建需要空的输出目录。发布后用独立配置目录启动支持匿名更新的旧版或测试构建，确保未提供 GitHub 凭据，在 WebUI 点击 **Update**，确认重启后 `/health` 返回目标版本，再次点击应显示已是最新版。

## Windows PowerShell 仅本地试包

```powershell
$test = [IO.Directory]::CreateTempSubdirectory().FullName
pwsh -NoProfile -File scripts/build-release.ps1 -Version v0.1.0 -AllowDirty -OutDir $test
go run ./tools/verifybin -version v0.1.0 $test
```

`-AllowDirty` 跳过工作区和 tag 检查，产物只供测试。输出目录须为空或不存在。上次构建有残留时先移到仓库外保留。

## 正式发布

1. 确认 T 集成测试通过、E 和发布脚本已通过独立审查。记录 Operator Gate 的 approval（item 467 e5198）、review（独立审查结论）和 rollback（下文）。由调度方在提供门禁脚本的工作区用 `scripts/Test-OperatorGate.ps1` 校验记录，并另行核对原始来源。缺少任一证据即停止。
2. 在干净的 `main` 上核对 HEAD 等于已验收的远端合并提交。确认 `dist/` 为空或不存在。使用新的 PowerShell 会话，启用原生命令失败即停止。

```powershell
$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $true
git fetch origin --tags
git switch main
git merge --ff-only origin/main
if ((git rev-parse HEAD) -ne (git rev-parse origin/main)) { throw 'HEAD differs from origin/main' }
if (git status --porcelain --untracked-files=all) { throw 'Dirty working tree' }
git log -1 --oneline
pwsh -NoProfile -File scripts/check.ps1
```

3. 对照验收记录确认上面的提交号和 `ALL CHECKS PASSED`。在该提交打 tag 并构建。正式包必须通过干净工作区与同名 tag 检查。

```powershell
git tag v0.1.0
pwsh -NoProfile -File scripts/build-release.ps1 -Version v0.1.0
go run ./tools/verifybin -version v0.1.0 dist
```

4. 核对四个包和 `SHA256SUMS.txt`。darwin/arm64、linux/amd64、linux/arm64 为 tar.gz，内含权限 0755 的 `ghc-proxy-go`。windows/amd64 为 zip，内含 `ghc-proxy-go.exe`。Mac 的签名命令检查无法证明已公证或能在真机运行。发布说明须列明 macOS M1–M6 的状态。把说明放在仓库外，以下以临时文件为例。

```powershell
$notes = New-TemporaryFile
"macOS M1–M6: not verified; waiting for Keyuan's manual test" | Set-Content -LiteralPath $notes.FullName
git push origin refs/tags/v0.1.0
$assets = (Get-ChildItem -LiteralPath dist -File).FullName
gh release create v0.1.0 @assets --verify-tag --title v0.1.0 --notes-file $notes.FullName
```

5. 重新下载全部资产，先对照本地原始清单，再逐个验证下载包的 SHA-256、格式和权限。保存验包输出，发现差异时执行回滚。

```powershell
$download = [IO.Directory]::CreateTempSubdirectory().FullName
gh release download v0.1.0 --dir $download
if ((Get-FileHash dist/SHA256SUMS.txt).Hash -ne (Get-FileHash (Join-Path $download SHA256SUMS.txt)).Hash) {
    throw 'Downloaded manifest differs from local build'
}
go run ./tools/verifybin -version v0.1.0 $download
```

## 回滚

- Release 有问题时，核对仓库、版本和影响后执行 `gh release delete v0.1.0 --yes --cleanup-tag`。这是首个版本，没有旧 Latest 可回退。核对远端 Release 和 tag 已删除，本地若仍有同名 tag，确认后用 `git tag -d v0.1.0` 清理。
- 若已推送 tag 但 `gh release create` 失败，先确认没有同名 Release（含草稿），并用 `git ls-remote origin refs/tags/vX.Y.Z` 核对远端 tag 仍指向本次提交。仅在确认是本次遗留的孤立 tag 后，执行 `git push origin :refs/tags/vX.Y.Z`，再用同一查询确认远端已无该 tag。将 `vX.Y.Z` 换成实际版本号。
- 代码有问题时，从最新 `main` 建修复分支，确认出错合并提交的第一父提交为原主线后执行 `git revert -m 1 <merge-sha>`。经 PR 审查、测试、合并和门禁后另发补丁版本（例如 `v0.1.1`）。不改写 `main` 历史，不复用已发布的版本号。
