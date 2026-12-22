# javdb-watcher

## Agent skills

### Issue tracker

Issues live in GitHub Issues, driven by the `gh` CLI — `/wayfinder` / `/to-tickets` / `/to-spec` publish there. See `docs/agents/issue-tracker.md`.

### Triage labels

Default five-label vocabulary: `needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`. See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: `GLOSSARY.md` and `docs/adr/` at the repo root, created lazily. See `docs/agents/domain.md`.

## 事实优先

这个仓的规模靠一条纪律压住：**没实测过的上游行为不写进规格**。`docs/seam.md` 是接缝的实测记录（qbt 与 mdc-ng 各自的真实配置，带采集日期与命令），缝那头变了先改它，再改规格。
