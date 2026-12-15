import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { keepPreviousData, useInfiniteQuery, useQuery, useQueryClient } from "@tanstack/react-query";
import * as RPopover from "@radix-ui/react-popover";
import {
  Plus, RefreshCw, Search, X, Filter as FilterIcon, Columns3, Download, PanelRight, Save, Undo2, Code2, Map as MapIcon, TableProperties, ChevronRight, ChevronLeft, FileUp, Info,
  MoreHorizontal, Scissors, Trash2, Timer,
} from "lucide-react";
import { ApiError, post } from "../../lib/api";
import { useDescribe, useDriver, qualified } from "../../lib/queries";
import { useWorkspace, toast, type Tab } from "../../lib/store";
import { levelNames, type BrowseRequest, type Cell, type Connection, type Filter, type Result, type RowEdit, type Sort, type Table, type Column } from "../../lib/types";
import { cellText, csvEscape, int } from "../../lib/format";
import { Alert, Button, Dialog, Empty, Menu, MenuContent, MenuItem, MenuSep, MenuTrigger, Spinner, Tip } from "../../components/ui";
import { openExport, openImport } from "../transfer/store";
import { DataGrid, type GridColumn } from "../grid/DataGrid";
import { Inspector } from "../grid/Inspector";
import { openObject } from "../workspace/actions";
import { DDLDialog, type DDLAction } from "../structure/DDLDialog";
import { ExpiryDialog } from "../keys/keys";
import { useStatus } from "../shell/status";
import { MapView, hasGeometry } from "../map/MapView";
import { useMediaQuery } from "../../lib/hooks";
import "./browse.css";

const PAGE_SIZES = [50, 100, 250, 500, 1000];
const ALL_CHUNK = 5000; // rows per request while loading everything
const ALL_CAP = 250_000; // rows the browser keeps at most
const ALL_WARN = 50_000; // ask before loading more than this
const HIDDEN = "__rowsmith_rowid";

function defaultPageSize() {
  try {
    const n = Number(localStorage.getItem("rowsmith.pageSize"));
    return PAGE_SIZES.includes(n) ? n : 100;
  } catch {
    return 100;
  }
}

interface BrowseState {
  filters: Filter[];
  sort: Sort[];
  search: string;
  where: string;
  hidden: string[];
  inspector: boolean;
  view: "grid" | "map";
  page?: number; // older tabs kept a page number
  offset?: number;
  pageSize?: number;
}

const OPS: { op: string; label: string; needs: "one" | "none" | "many" | "two"; kinds?: string[] }[] = [
  { op: "=", label: "=", needs: "one" },
  { op: "!=", label: "≠", needs: "one" },
  { op: "contains", label: "contains", needs: "one" },
  { op: "startswith", label: "starts with", needs: "one" },
  { op: "endswith", label: "ends with", needs: "one" },
  { op: ">", label: ">", needs: "one" },
  { op: ">=", label: "≥", needs: "one" },
  { op: "<", label: "<", needs: "one" },
  { op: "<=", label: "≤", needs: "one" },
  { op: "between", label: "between", needs: "two" },
  { op: "in", label: "is one of", needs: "many" },
  { op: "notin", label: "is not one of", needs: "many" },
  { op: "like", label: "LIKE", needs: "one" },
  { op: "notlike", label: "NOT LIKE", needs: "one" },
  { op: "regexp", label: "matches regex", needs: "one" },
  { op: "null", label: "is NULL", needs: "none" },
  { op: "notnull", label: "is not NULL", needs: "none" },
  { op: "empty", label: "is empty", needs: "none" },
];

export function filterLabel(f: Filter) {
  const op = OPS.find((o) => o.op === f.op);
  if (!op) return `${f.column} ${f.op}`;
  if (op.needs === "none") return `${f.column} ${op.label}`;
  if (op.needs === "many") return `${f.column} ${op.label} (${(f.values ?? []).join(", ")})`;
  if (op.needs === "two") return `${f.column} between ${f.values?.[0]} and ${f.values?.[1]}`;
  return `${f.column} ${op.label} ${String(f.value)}`;
}

function toGridColumns(res: Result | undefined, table: Table | undefined): { cols: GridColumn[]; map: number[] } {
  if (!res) return { cols: [], map: [] };
  const byName = new Map<string, Column>((table?.columns ?? []).map((c) => [c.name, c]));
  const fks = new Map<string, NonNullable<Table["foreignKeys"]>[number]>();
  for (const fk of table?.foreignKeys ?? []) if (fk.columns.length === 1) fks.set(fk.columns[0], fk);
  const cols: GridColumn[] = [];
  const map: number[] = [];
  res.columns.forEach((rc, i) => {
    if (rc.name === HIDDEN) return;
    const c = byName.get(rc.name);
    cols.push({
      name: rc.name,
      type: c?.type ?? rc.type.toLowerCase(),
      kind: c?.kind ?? rc.kind,
      pk: c?.primaryKey,
      fk: fks.get(rc.name),
      nullable: c?.nullable,
      enumValues: c?.enum,
      readOnly: !!c?.generated,
      comment: c?.comment,
    });
    map.push(i);
  });
  return { cols, map };
}

export function BrowseTab({ tab, conn, active }: { tab: Tab; conn: Connection; active: boolean }) {
  const ref = tab.ref!;
  const drv = useDriver(conn.driver);
  const qc = useQueryClient();
  const updateTab = useWorkspace((s) => s.updateTab);
  const pinTab = useWorkspace((s) => s.pinTab);
  const setStatus = useStatus((s) => s.set);
  const narrow = useMediaQuery("(max-width: 640px)");
  const saved = (tab.state as Partial<BrowseState> | undefined) ?? {};
  const [st, setSt] = useState<BrowseState>({ filters: [], sort: [], search: "", where: "", hidden: [], inspector: false, view: "grid", ...saved });
  const [searchDraft, setSearchDraft] = useState(st.search);
  const [whereDraft, setWhereDraft] = useState(st.where);
  const [showWhere, setShowWhere] = useState(!!st.where);
  const [activeCell, setActiveCell] = useState<{ r: number; c: number } | null>(null);
  const [ddl, setDdl] = useState<DDLAction | null>(null);
  const [expiry, setExpiry] = useState(false);
  const [edits, setEdits] = useState<{ updates: Map<number, Record<string, unknown>>; inserts: Record<string, unknown>[]; deletes: Set<number> }>(() => ({ updates: new Map(), inserts: [], deletes: new Set() }));
  const [confirm, setConfirm] = useState(false);
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState("");
  const [sqlShown, setSqlShown] = useState(false);

  const desc = useDescribe(conn.id, ref);
  const table = desc.data;

  const patchState = useCallback((p: Partial<BrowseState>) => {
    setSt((s) => {
      const next = { ...s, ...p };
      updateTab(tab.id, { state: next as unknown as Record<string, unknown> });
      return next;
    });
  }, [tab.id, updateTab]);

  // Debounced quick search.
  useEffect(() => {
    const t = setTimeout(() => searchDraft !== st.search && patchState({ search: searchDraft }), 350);
    return () => clearTimeout(t);
  }, [searchDraft, st.search, patchState]);

  const req: Omit<BrowseRequest, "offset" | "limit"> = { ref, filters: st.filters, sort: st.sort, search: st.search || undefined, where: st.where || undefined };
  const key = ["browse", conn.id, ref.database ?? "", ref.schema ?? "", ref.name, JSON.stringify(req)];

  // Paging: one page at a time, or every row in chunks when asked.
  const pageSize = st.pageSize && PAGE_SIZES.includes(st.pageSize) ? st.pageSize : defaultPageSize();
  // Pages move by rows actually shown, so a page cut short by large values
  // never skips rows.
  const offset = st.offset ?? (st.page ?? 0) * pageSize;
  const page = Math.floor(offset / pageSize);
  const [all, setAll] = useState(false);
  const [allStopped, setAllStopped] = useState(false);
  const [askAll, setAskAll] = useState(false);
  const reqKey = JSON.stringify(req);
  const lastReq = useRef(reqKey);
  useEffect(() => {
    // New filters or sort start from the first page.
    if (lastReq.current !== reqKey) {
      lastReq.current = reqKey;
      if (offset !== 0) patchState({ offset: 0, page: undefined });
      setAll(false);
    }
  }, [reqKey, offset, patchState]);

  const pageQ = useQuery({
    queryKey: [...key, "page", pageSize, offset],
    queryFn: ({ signal }) => post<Result>(`c/${conn.id}/browse`, { ...req, offset, limit: pageSize }, signal),
    placeholderData: keepPreviousData,
    enabled: !all,
    staleTime: 30_000,
    retry: false,
  });
  const allQ = useInfiniteQuery({
    queryKey: [...key, "all"],
    initialPageParam: 0,
    queryFn: ({ pageParam, signal }) => post<Result>(`c/${conn.id}/browse`, { ...req, offset: pageParam, limit: ALL_CHUNK }, signal),
    getNextPageParam: (last, pages) => {
      const got = pages.reduce((n, p) => n + p.rows.length, 0);
      return last.truncated && !last.clipped && got < ALL_CAP ? got : undefined; // large values stop the load
    },
    enabled: all,
    staleTime: 30_000,
    retry: false,
  });
  useEffect(() => {
    if (all && !allStopped && allQ.hasNextPage && !allQ.isFetchingNextPage && !allQ.isError) allQ.fetchNextPage();
  }, [all, allStopped, allQ.hasNextPage, allQ.isFetchingNextPage, allQ.isError, allQ.data?.pages.length]); // eslint-disable-line react-hooks/exhaustive-deps
  const data = {
    error: all ? allQ.error : pageQ.error,
    isFetching: all ? allQ.isFetching : pageQ.isFetching,
    refetch: () => (all ? allQ.refetch() : pageQ.refetch()),
  };
  const count = useQuery({
    queryKey: ["count", ...key.slice(1)],
    queryFn: ({ signal }) => post<{ rows: number; exact: boolean }>(`c/${conn.id}/count`, { ...req, offset: 0, limit: 0 }, signal),
    staleTime: 60_000,
    retry: false,
  });

  const first = all ? allQ.data?.pages[0] : pageQ.data;
  const { cols, map } = useMemo(() => toGridColumns(first, table), [first, table]);
  const loaded = useMemo(() => (all ? (allQ.data?.pages ?? []).flatMap((p) => p.rows) : pageQ.data?.rows ?? []), [all, allQ.data, pageQ.data]);
  const hasNextPage = !all && !!pageQ.data?.truncated;
  const allCapped = all && !allQ.hasNextPage && !!allQ.data?.pages.at(-1)?.truncated;
  const allClipped = all && !!allQ.data?.pages.at(-1)?.clipped;
  const pageClipped = !all && !!pageQ.data?.clipped;
  const allLoading = all && !allStopped && (allQ.isFetching || !!allQ.hasNextPage);
  const visibleCols = cols.filter((c) => !st.hidden.includes(c.name));
  const visIdx = visibleCols.map((c) => cols.indexOf(c));

  // Rows as displayed: pending inserts first, then loaded rows with edits applied.
  const nIns = edits.inserts.length;
  const displayRows = useMemo(() => {
    const out: Cell[][] = [];
    for (const ins of edits.inserts) out.push(visIdx.map((i) => (cols[i].name in ins ? (ins[cols[i].name] as Cell) : null)));
    loaded.forEach((row, r) => {
      const up = edits.updates.get(r);
      out.push(visIdx.map((i) => (up && cols[i].name in up ? (up[cols[i].name] as Cell) : row[map[i]])));
    });
    return out;
  }, [loaded, edits, visIdx.join(","), cols, map]); // eslint-disable-line react-hooks/exhaustive-deps

  const editable = !!table?.editable && !!drv?.caps.editRows && conn.access !== "read" && !conn.readOnly;
  const canImport = conn.access !== "read" && !conn.readOnly && (table?.kind === "table" || table?.kind === "partitioned_table" || table?.kind === "collection") && !!drv?.caps.editRows;
  const canDDL = !!drv?.caps.ddl && conn.access !== "read" && !conn.readOnly;
  const kind = table?.kind ?? ref.kind ?? "table";
  // Keys of a key-value store: strings and JSON documents hold one value, so they take no new rows.
  const keys = !!drv?.caps.keys;
  const oneValue = keys && (kind === "string" || kind === "ReJSON-RL");
  const L = levelNames(drv);
  const couch = drv?.dialect === "couchdb";
  // A CouchDB view is read by key ranges: it takes filters on its key only.
  const keyOnly = couch && kind === "view";
  const cond = whereHint(drv?.dialect, !!drv?.caps.documents);
  const expires = keys ? table?.options?.Expires : undefined;
  const pendingCount = edits.updates.size + edits.inserts.length + edits.deletes.size;

  useEffect(() => {
    if (!active) return;
    const total = count.data ? `${count.data.exact ? "" : "≈ "}${int(count.data.rows)}` : "";
    const rows = all
      ? `${int(loaded.length)} loaded${total ? " of " + total : ""}`
      : loaded.length ? `rows ${int(offset + 1)}–${int(offset + loaded.length)}${total ? " of " + total : ""}` : total ? `${total} rows` : "";
    setStatus(tab.id, { rows, ms: first?.durationMs, note: pendingCount ? `${pendingCount} unsaved change${pendingCount > 1 ? "s" : ""}` : undefined });
  }, [active, all, offset, loaded.length, count.data, first?.durationMs, pendingCount, tab.id, setStatus]);

  // Navigation keeps unsaved edits safe: they belong to the rows on screen.
  const guard = () => {
    if (pendingCount === 0) return true;
    toast.info("Save or discard your changes first", "Unsaved edits belong to the rows on this page.");
    return false;
  };
  const totalRows = count.data?.rows;
  const pages = totalRows !== undefined ? Math.max(1, Math.ceil(totalRows / pageSize)) : undefined;
  const goOffset = (n: number) => {
    if (!guard()) return;
    patchState({ offset: Math.max(0, n), page: undefined });
    setActiveCell(null);
  };
  const goPage = (n: number) => goOffset(n * pageSize);
  const setPageSize = (n: number) => {
    if (!guard()) return;
    try {
      localStorage.setItem("rowsmith.pageSize", String(n));
    } catch {
      /* storage unavailable */
    }
    patchState({ pageSize: n }); // the first row on screen stays
  };
  const startAll = (confirmed = false) => {
    if (!guard()) return;
    if (!confirmed && totalRows !== undefined && totalRows > ALL_WARN) return setAskAll(true);
    setAskAll(false);
    setAllStopped(false);
    setAll(true);
    setActiveCell(null);
  };
  const backToPages = () => {
    if (!guard()) return;
    setAll(false);
    setAllStopped(false);
  };

  // Editing -------------------------------------------------------------------------
  const rowKeyOf = (loadedIdx: number): Record<string, Cell> => {
    const row = loaded[loadedIdx];
    const names = first!.columns.map((c) => c.name);
    const val = (n: string) => row[names.indexOf(n)];
    if (table?.rowKeyKind === "rowid") return { [HIDDEN]: val(HIDDEN) };
    if (table?.rowKeyKind === "all") return Object.fromEntries(names.filter((n) => n !== HIDDEN).map((n) => [n, val(n)]));
    return Object.fromEntries((table?.rowKey ?? []).map((n) => [n, val(n)]));
  };

  const commitEdit = (r: number, c: number, value: unknown) => {
    pinTab(tab.id);
    const name = visibleCols[c].name;
    setEdits((e) => {
      if (r < e.inserts.length) {
        const inserts = e.inserts.map((row, i) => (i === r ? { ...row, [name]: value } : row));
        return { ...e, inserts };
      }
      const li = r - e.inserts.length;
      const updates = new Map(e.updates);
      const orig = loaded[li]?.[map[cols.indexOf(visibleCols[c])]];
      const cur = { ...(updates.get(li) ?? {}) };
      if (cellText(orig as Cell) === (value === null ? "" : String(value)) && (orig === null) === (value === null)) delete cur[name];
      else cur[name] = value;
      if (Object.keys(cur).length) updates.set(li, cur);
      else updates.delete(li);
      return { ...e, updates };
    });
  };

  const deleteRows = (rs: number[]) => {
    pinTab(tab.id);
    setEdits((e) => {
      const deletes = new Set(e.deletes);
      const insertsToDrop = new Set(rs.filter((r) => r < e.inserts.length));
      for (const r of rs) if (r >= e.inserts.length) {
        const li = r - e.inserts.length;
        if (deletes.has(li)) deletes.delete(li);
        else deletes.add(li);
      }
      return { ...e, deletes, inserts: e.inserts.filter((_, i) => !insertsToDrop.has(i)) };
    });
  };

  const addRow = () => {
    pinTab(tab.id);
    setEdits((e) => ({ ...e, inserts: [{}, ...e.inserts] }));
  };

  const discard = () => setEdits({ updates: new Map(), inserts: [], deletes: new Set() });

  const buildEdits = (): RowEdit[] => {
    const out: RowEdit[] = [];
    for (const ins of edits.inserts) out.push({ op: "insert", values: ins });
    for (const [li, values] of edits.updates) if (!edits.deletes.has(li)) out.push({ op: "update", key: rowKeyOf(li), values });
    for (const li of edits.deletes) out.push({ op: "delete", key: rowKeyOf(li) });
    return out;
  };

  const save = async (confirmed = false) => {
    setSaving(true);
    setSaveError("");
    try {
      const res = await post<{ applied: number }>(`c/${conn.id}/edit`, { ref, edits: buildEdits(), confirm: confirmed });
      toast.success(`Saved ${res.applied} change${res.applied === 1 ? "" : "s"}`, qualified(ref, drv?.quoteChar ?? '"'));
      discard();
      setConfirm(false);
      await qc.invalidateQueries({ queryKey: ["browse", conn.id, ref.database ?? "", ref.schema ?? "", ref.name] });
      qc.invalidateQueries({ queryKey: ["count", conn.id] });
    } catch (e) {
      if (e instanceof ApiError && e.code === "confirm_required") setConfirm(true);
      else setSaveError(e instanceof ApiError ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  const rowState = (r: number) => (r < nIns ? "new" : edits.deletes.has(r - nIns) ? "deleted" : edits.updates.has(r - nIns) ? "dirty" : "clean");
  const cellDirty = (r: number, c: number) => {
    const name = visibleCols[c]?.name;
    if (r < nIns) return name in edits.inserts[r];
    return !!edits.updates.get(r - nIns) && name in edits.updates.get(r - nIns)!;
  };

  const openFK = (col: GridColumn, value: Cell) => {
    const fk = col.fk!;
    const target = { database: fk.refTable.database ?? ref.database, schema: fk.refTable.schema ?? ref.schema, name: fk.refTable.name, kind: "table" };
    const id = openObject(conn, target, "browse", false);
    useWorkspace.getState().updateTab(id, { state: { filters: [{ column: fk.refColumns[fk.columns.indexOf(col.name)] ?? fk.refColumns[0], op: "=", value: cellText(value) }], sort: [], search: "", where: "", hidden: [], inspector: false, view: "grid" } });
  };

  const filterBy = (col: GridColumn, value: Cell, exclude: boolean) => {
    const f: Filter = value === null ? { column: col.name, op: exclude ? "notnull" : "null" } : { column: col.name, op: exclude ? "!=" : "=", value: cellText(value) };
    patchState({ filters: [...st.filters, f] });
  };

  const onSort = (column: string, additive: boolean) => {
    const cur = st.sort.find((s) => s.column === column);
    let next: Sort[];
    if (!cur) next = additive ? [...st.sort, { column, desc: false }] : [{ column, desc: false }];
    else if (!cur.desc) next = st.sort.map((s) => (s.column === column ? { ...s, desc: true } : s));
    else next = st.sort.filter((s) => s.column !== column);
    patchState({ sort: next });
  };

  const exportLoaded = (fmt: "csv" | "json") => {
    const names = visibleCols.map((c) => c.name);
    let body: string;
    if (fmt === "csv") body = [names.map((n) => csvEscape(n)).join(","), ...displayRows.map((r) => r.map((v) => csvEscape(cellText(v))).join(","))].join("\n");
    else body = JSON.stringify(displayRows.map((r) => Object.fromEntries(names.map((n, i) => [n, r[i]]))), null, 2);
    const a = document.createElement("a");
    a.href = URL.createObjectURL(new Blob([body], { type: fmt === "csv" ? "text/csv" : "application/json" }));
    a.download = `${ref.name}.${fmt}`;
    a.click();
  };

  const err = (data.error ?? desc.error) as Error | null;
  const geo = hasGeometry(visibleCols.map((c) => ({ name: c.name, kind: c.kind })));

  return (
    <div className="browse">
      <div className="browse__bar">
        <FilterBar cols={cols} filters={st.filters} onChange={(filters) => patchState({ filters })} />
        {expires && (
          <Tip label={canDDL ? "Change the expiry" : "The key's expiry"}>
            <Button size="sm" variant="ghost" className="keyttl" onClick={() => canDDL && setExpiry(true)} aria-label="Expiry">
              <Timer /> {expires === "never" ? "No expiry" : `Expires ${expires}`}
            </Button>
          </Tip>
        )}
        <span className="spacer" />
        {!keyOnly && (
          <label className="browse__search">
            <Search />
            <input className="input" placeholder="Search rows" value={searchDraft} onChange={(e) => setSearchDraft(e.target.value)} aria-label="Search rows" />
            {searchDraft && <button className="browse__clear" aria-label="Clear search" onClick={() => { setSearchDraft(""); patchState({ search: "" }); }}><X /></button>}
          </label>
        )}
        {(drv?.caps.sql || drv?.caps.documents) && !keyOnly && (
          <Tip label={cond.tip}>
            <Button size="sm" variant={showWhere ? "default" : "ghost"} icon onClick={() => setShowWhere(!showWhere)} aria-label="Raw condition"><Code2 /></Button>
          </Tip>
        )}
        <ColumnsMenu cols={cols} hidden={st.hidden} onChange={(hidden) => patchState({ hidden })} />
        {geo && (
          <div className="segmented" role="group" aria-label="View">
            <button aria-pressed={st.view === "grid"} onClick={() => patchState({ view: "grid" })}><TableProperties /> Grid</button>
            <button aria-pressed={st.view === "map"} onClick={() => patchState({ view: "map" })}><MapIcon /> Map</button>
          </div>
        )}
        <Tip label="Refresh">
          <Button size="sm" variant="ghost" icon onClick={() => { data.refetch(); count.refetch(); }} aria-label="Refresh"><RefreshCw className={data.isFetching ? "spin" : ""} /></Button>
        </Tip>
        <Menu>
          <MenuTrigger asChild>
            <Button size="sm" variant="ghost" icon aria-label="Export"><Download /></Button>
          </MenuTrigger>
          <MenuContent align="end">
            <MenuItem icon={<Download />} onSelect={() => openExport(conn, { kind: "table", ref, browse: { filters: st.filters, sort: st.sort, search: st.search || undefined, where: st.where || undefined }, rows: count.data?.rows, filtered: !!(st.filters.length || st.search || st.where) })}
              hint={count.data ? `${count.data.exact ? "" : "≈"}${int(count.data.rows)}` : undefined}>
              Export {st.filters.length || st.search || st.where ? "matching" : "all"} rows…
            </MenuItem>
            {canImport && <MenuItem icon={<FileUp />} onSelect={() => openImport(conn, { kind: "table", ref })}>Import into this {L.table}…</MenuItem>}
            <MenuSep />
            <MenuItem onSelect={() => exportLoaded("csv")} hint={`${int(displayRows.length)} rows`}>Loaded rows as CSV</MenuItem>
            <MenuItem onSelect={() => exportLoaded("json")} hint={`${int(displayRows.length)} rows`}>Loaded rows as JSON</MenuItem>
          </MenuContent>
        </Menu>
        <Menu>
          <MenuTrigger asChild>
            <Button size="sm" variant="ghost" icon aria-label="More"><MoreHorizontal /></Button>
          </MenuTrigger>
          <MenuContent align="end">
            <MenuItem icon={<TableProperties />} onSelect={() => openObject(conn, ref, "structure")}>Structure</MenuItem>
            {canDDL && (
              <>
                <MenuSep />
                {kind === "table" && !couch && <MenuItem icon={<Scissors />} danger onSelect={() => setDdl("truncate")}>Empty {L.table}…</MenuItem>}
                {keys && <MenuItem icon={<Timer />} onSelect={() => setExpiry(true)}>Set expiry…</MenuItem>}
                {kind !== "system" && (
                  <MenuItem icon={<Trash2 />} danger onSelect={() => setDdl("drop")}>{keys ? "Delete key…" : `Drop ${kind === "table" || kind === "collection" ? L.table : kind.replace("_", " ")}…`}</MenuItem>
                )}
              </>
            )}
          </MenuContent>
        </Menu>
        {ddl && <DDLDialog conn={conn} action={ddl} target={{ ...ref, kind }} onClose={() => setDdl(null)} />}
        {expiry && <ExpiryDialog conn={conn} target={ref} current={expires} onClose={() => setExpiry(false)} />}
        {!narrow && (
          <Tip label="Value inspector">
            <Button size="sm" variant={st.inspector ? "default" : "ghost"} icon onClick={() => patchState({ inspector: !st.inspector })} aria-label="Toggle inspector"><PanelRight /></Button>
          </Tip>
        )}
        {editable && !oneValue && (
          <Button size="sm" onClick={addRow}><Plus /> Row</Button>
        )}
      </div>
      {showWhere && (
        <form className="browse__where" onSubmit={(e) => { e.preventDefault(); patchState({ where: whereDraft }); }}>
          <span className="mono browse__where-kw">{cond.keyword}</span>
          <input className="input input--mono" value={whereDraft} onChange={(e) => setWhereDraft(e.target.value)}
            placeholder={cond.placeholder} spellCheck={false} aria-label={cond.tip} />
          <Button size="sm" type="submit">Apply</Button>
          {st.where && <Button size="sm" variant="ghost" onClick={() => { setWhereDraft(""); patchState({ where: "" }); }}>Clear</Button>}
        </form>
      )}

      {pageClipped && (
        <div className="browse__clipped" role="status">
          <Info /> This page holds {int(loaded.length)} of {int(pageSize)} rows because its values are large. Next continues from row {int(offset + loaded.length + 1)}.
        </div>
      )}
      <div className="browse__body">
        {err ? (
          <div className="browse__error"><Alert kind="danger" title="Could not load rows">{err.message}</Alert></div>
        ) : !first ? (
          <div className="browse__loading"><Spinner large /></div>
        ) : st.view === "map" && geo ? (
          <MapView columns={visibleCols.map((c) => ({ name: c.name, kind: c.kind }))} rows={displayRows} onPick={(r) => { setActiveCell({ r, c: 0 }); patchState({ inspector: true, view: "grid" }); }} />
        ) : narrow ? (
          <CardList cols={visibleCols} rows={displayRows} onOpen={(r) => setActiveCell({ r, c: 0 })} hasMore={false} onMore={() => {}} loading={allLoading || pageQ.isFetching} rowState={rowState} />
        ) : (
          <DataGrid
            columns={visibleCols}
            rows={displayRows}
            rowState={rowState}
            cellDirty={cellDirty}
            hasMore={false}
            loadingMore={allLoading}
            rowNumberOffset={(all ? 0 : offset) - nIns}
            scrollKey={`${all}:${offset}:${pageSize}`}
            sort={st.sort}
            onSort={onSort}
            editable={editable}
            onCommitEdit={commitEdit}
            onDeleteRows={editable ? deleteRows : undefined}
            onOpenFK={openFK}
            onFilterBy={filterBy}
            onInspect={(r, c) => { setActiveCell({ r, c }); patchState({ inspector: true }); }}
            onActiveChange={(r, c) => setActiveCell({ r, c })}
            tableName={qualified(ref, drv?.quoteChar ?? '"')}
            quote={drv?.quoteChar}
            empty={
              page > 0 && !all ? (
                <Empty title="No rows on this page" action={<Button size="sm" onClick={() => goPage(0)}>First page</Button>}>The table has fewer rows than the count estimated.</Empty>
              ) : (
                <Empty title={st.filters.length || st.search || st.where ? "No rows match" : "This table is empty"}>
                  {st.filters.length || st.search || st.where ? "Loosen the filters to see more." : editable ? "Add the first row with the + Row button." : null}
                </Empty>
              )
            }
          />
        )}
        {st.inspector && !narrow && st.view === "grid" && (
          <Inspector
            column={activeCell ? visibleCols[activeCell.c] : undefined}
            value={activeCell ? displayRows[activeCell.r]?.[activeCell.c] : undefined}
            editable={editable && !!activeCell && !visibleCols[activeCell.c]?.readOnly}
            onChange={(v) => activeCell && commitEdit(activeCell.r, activeCell.c, v)}
            onClose={() => patchState({ inspector: false })}
          />
        )}
        {narrow && activeCell && (
          <RowSheet cols={visibleCols} row={displayRows[activeCell.r]} editable={editable} onClose={() => setActiveCell(null)}
            onChange={(c, v) => commitEdit(activeCell.r, c, v)} onDelete={editable ? () => { deleteRows([activeCell.r]); setActiveCell(null); } : undefined} />
        )}
      </div>

      <div className="browse__foot">
        <Pager
          all={all} loading={allLoading} capped={allCapped} clipped={allClipped} loaded={loaded.length} offset={offset} page={page} pageSize={pageSize} pages={pages}
          total={count.data ? `${count.data.exact ? "" : "≈ "}${int(count.data.rows)}` : count.isLoading ? "…" : ""}
          hasNext={hasNextPage} fetching={pageQ.isFetching && !all}
          onPage={goPage} onNext={() => goOffset(offset + loaded.length)} onPrev={() => goOffset(offset - pageSize)} onPageSize={setPageSize} onAll={() => startAll()} onStop={() => setAllStopped(true)} onBack={backToPages} />
        {first?.sql && (
          <button className="browse__sql mono truncate" onClick={() => setSqlShown(!sqlShown)} title="Generated SQL">
            <ChevronRight className={sqlShown ? "rot" : ""} />{sqlShown ? first.sql : first.sql.slice(0, 120)}
          </button>
        )}
        <span className="spacer" />
        {pendingCount > 0 && (
          <div className="savebar">
            <span className="savebar__summary">
              {edits.updates.size > 0 && <span className="pill pill--dirty">{edits.updates.size} edited</span>}
              {edits.inserts.length > 0 && <span className="pill pill--new">{edits.inserts.length} new</span>}
              {edits.deletes.size > 0 && <span className="pill pill--del">{edits.deletes.size} deleted</span>}
            </span>
            {saveError && <span className="savebar__err truncate" title={saveError}>{saveError}</span>}
            <Button size="sm" variant="ghost" onClick={discard}><Undo2 /> Discard</Button>
            <Button size="sm" variant="primary" onClick={() => save(false)} loading={saving}><Save /> Save changes</Button>
          </div>
        )}
      </div>

      <Dialog open={askAll} onOpenChange={setAskAll} title={`Load ${totalRows !== undefined ? int(totalRows) : "all"} rows?`}
        description={totalRows !== undefined && totalRows > ALL_CAP
          ? `The browser keeps at most ${int(ALL_CAP)} rows, so the first ${int(ALL_CAP)} are loaded. Export the table to get every row.`
          : "Loading this many rows takes a while and makes the grid heavier. You can stop at any time."}
        footer={<>
          <Button onClick={() => setAskAll(false)}>Cancel</Button>
          <Button onClick={() => { setAskAll(false); openExport(conn, { kind: "table", ref, browse: { filters: st.filters, sort: st.sort, search: st.search || undefined, where: st.where || undefined }, rows: totalRows, filtered: !!(st.filters.length || st.search || st.where) }); }}><Download /> Export instead</Button>
          <Button variant="primary" onClick={() => startAll(true)}>Load {int(Math.min(totalRows ?? ALL_CAP, ALL_CAP))} rows</Button>
        </>} />

      <Dialog open={confirm} onOpenChange={setConfirm} title="Save changes to production?"
        description={`${conn.name} is marked as production. ${pendingCount} change${pendingCount === 1 ? "" : "s"} will be written in a single transaction.`}
        footer={<><Button onClick={() => setConfirm(false)}>Cancel</Button><Button variant="danger" loading={saving} onClick={() => save(true)}>Write {pendingCount} change{pendingCount === 1 ? "" : "s"} to production</Button></>}
      />
    </div>
  );
}

// ---- Filters ---------------------------------------------------------------------

function FilterBar({ cols, filters, onChange }: { cols: GridColumn[]; filters: Filter[]; onChange(f: Filter[]): void }) {
  const [open, setOpen] = useState(false);
  const [editIdx, setEditIdx] = useState<number | null>(null);
  return (
    <div className="filters">
      {filters.map((f, i) => (
        <span key={i} className="chip">
          <button className="chip__body mono" onClick={() => { setEditIdx(i); setOpen(true); }}>{filterLabel(f)}</button>
          <button className="chip__x" aria-label="Remove filter" onClick={() => onChange(filters.filter((_, j) => j !== i))}><X /></button>
        </span>
      ))}
      <RPopover.Root open={open} onOpenChange={(o) => { setOpen(o); if (!o) setEditIdx(null); }}>
        <RPopover.Trigger asChild>
          <Button size="sm" variant="ghost"><FilterIcon /> {filters.length ? "Add" : "Filter"}</Button>
        </RPopover.Trigger>
        <RPopover.Portal>
          <RPopover.Content className="popover filterpop" align="start" sideOffset={6}>
            <FilterEditor cols={cols} initial={editIdx !== null ? filters[editIdx] : undefined}
              onDone={(f) => {
                if (editIdx !== null) onChange(filters.map((x, j) => (j === editIdx ? f : x)));
                else onChange([...filters, f]);
                setOpen(false);
                setEditIdx(null);
              }} />
          </RPopover.Content>
        </RPopover.Portal>
      </RPopover.Root>
      {filters.length > 1 && <Button size="sm" variant="ghost" onClick={() => onChange([])}>Clear all</Button>}
    </div>
  );
}

function FilterEditor({ cols, initial, onDone }: { cols: GridColumn[]; initial?: Filter; onDone(f: Filter): void }) {
  const [column, setColumn] = useState(initial?.column ?? cols[0]?.name ?? "");
  const [op, setOp] = useState(initial?.op ?? "=");
  const [value, setValue] = useState(initial?.value !== undefined ? String(initial.value) : initial?.values?.join(", ") ?? "");
  const [value2, setValue2] = useState(initial?.values?.[1] !== undefined ? String(initial.values[1]) : "");
  const meta = OPS.find((o) => o.op === op)!;
  const col = cols.find((c) => c.name === column);
  const submit = (e: React.FormEvent) => {
    e.preventDefault();
    if (!column) return;
    if (meta.needs === "none") onDone({ column, op });
    else if (meta.needs === "many") onDone({ column, op, values: value.split(",").map((s) => s.trim()).filter(Boolean) });
    else if (meta.needs === "two") onDone({ column, op, values: [value.split(",")[0]?.trim() ?? value, value2] });
    else onDone({ column, op, value });
  };
  return (
    <form className="col gap-3" onSubmit={submit}>
      <div className="eyebrow">Filter rows</div>
      <select className="select" value={column} onChange={(e) => setColumn(e.target.value)} aria-label="Column">
        {cols.map((c) => <option key={c.name} value={c.name}>{c.name} · {c.type}</option>)}
      </select>
      <select className="select" value={op} onChange={(e) => setOp(e.target.value)} aria-label="Operator">
        {OPS.map((o) => <option key={o.op} value={o.op}>{o.label}</option>)}
      </select>
      {meta.needs !== "none" && (
        col?.enumValues?.length && (meta.needs === "one") ? (
          <select className="select" value={value} onChange={(e) => setValue(e.target.value)} aria-label="Value">
            <option value="">Choose…</option>
            {col.enumValues.map((v) => <option key={v}>{v}</option>)}
          </select>
        ) : (
          <input className="input" autoFocus value={value} onChange={(e) => setValue(e.target.value)} placeholder={meta.needs === "many" ? "comma, separated, values" : meta.needs === "two" ? "from" : "value"} aria-label="Value" />
        )
      )}
      {meta.needs === "two" && <input className="input" value={value2} onChange={(e) => setValue2(e.target.value)} placeholder="to" aria-label="Second value" />}
      <Button type="submit" variant="primary" size="sm">{initial ? "Update filter" : "Apply filter"}</Button>
    </form>
  );
}

function ColumnsMenu({ cols, hidden, onChange }: { cols: GridColumn[]; hidden: string[]; onChange(h: string[]): void }) {
  const [q, setQ] = useState("");
  return (
    <RPopover.Root>
      <Tip label="Choose columns">
        <RPopover.Trigger asChild>
          <Button size="sm" variant={hidden.length ? "default" : "ghost"} icon aria-label="Columns"><Columns3 /></Button>
        </RPopover.Trigger>
      </Tip>
      <RPopover.Portal>
        <RPopover.Content className="popover colsmenu" align="end" sideOffset={6}>
          <div className="row gap-3">
            <input className="input" placeholder="Find column" value={q} onChange={(e) => setQ(e.target.value)} />
          </div>
          <div className="row gap-3 colsmenu__actions">
            <button className="link-button" onClick={() => onChange([])}>Show all</button>
            <button className="link-button" onClick={() => onChange(cols.map((c) => c.name))}>Hide all</button>
            <span className="spacer" />
            <span className="faint">{cols.length - hidden.length}/{cols.length}</span>
          </div>
          <div className="colsmenu__list">
            {cols.filter((c) => c.name.toLowerCase().includes(q.toLowerCase())).map((c) => (
              <label key={c.name} className="check colsmenu__item">
                <input type="checkbox" checked={!hidden.includes(c.name)} onChange={(e) => onChange(e.target.checked ? hidden.filter((h) => h !== c.name) : [...hidden, c.name])} />
                <span className="truncate grow">{c.name}</span>
                <span className="mono faint">{c.type}</span>
              </label>
            ))}
          </div>
        </RPopover.Content>
      </RPopover.Portal>
    </RPopover.Root>
  );
}

// ---- Mobile card list ------------------------------------------------------------

function Pager({ all, loading, capped, clipped, loaded, offset, page, pageSize, pages, total, hasNext, fetching, onPage, onNext, onPrev, onPageSize, onAll, onStop, onBack }: {
  all: boolean; loading: boolean; capped: boolean; clipped: boolean; loaded: number; offset: number; page: number; pageSize: number; pages?: number; total: string; hasNext: boolean; fetching: boolean;
  onPage(n: number): void; onNext(): void; onPrev(): void; onPageSize(n: number): void; onAll(): void; onStop(): void; onBack(): void;
}) {
  const [draft, setDraft] = useState(String(page + 1));
  useEffect(() => setDraft(String(page + 1)), [page]);
  const jump = () => {
    const n = Math.round(Number(draft));
    if (!Number.isFinite(n) || n < 1) return setDraft(String(page + 1));
    onPage(Math.min(n, pages ?? n) - 1);
  };
  if (all) {
    return (
      <div className="pager" role="group" aria-label="Rows">
        <span className="tnum pager__range">
          {loading ? <>Loading {int(loaded)}{total ? <span className="faint"> of {total}</span> : null}…</>
            : clipped ? <>First {int(loaded)} rows <span className="faint">· the values are large; export for the rest</span></>
            : capped ? <>First {int(loaded)} rows <span className="faint">· the browser limit; export for the rest</span></>
            : <>All {int(loaded)} rows</>}
        </span>
        {loading && <><Spinner /><Button size="sm" variant="ghost" onClick={onStop}>Stop</Button></>}
        <Button size="sm" variant="ghost" onClick={onBack}>Back to pages</Button>
      </div>
    );
  }
  const from = loaded ? offset + 1 : 0;
  return (
    <div className="pager" role="group" aria-label="Pages">
      <span className="tnum pager__range">
        {loaded ? `${int(from)}–${int(from + loaded - 1)}` : "0"}{total ? <span className="faint"> of {total}</span> : null}
      </span>
      <Button size="sm" variant="ghost" icon disabled={offset === 0} onClick={onPrev} aria-label="Previous page"><ChevronLeft /></Button>
      <label className="pager__page">
        <input className="input tnum" value={draft} inputMode="numeric" aria-label="Page"
          onChange={(e) => setDraft(e.target.value.replace(/\D/g, ""))} onBlur={jump} onKeyDown={(e) => e.key === "Enter" && jump()} />
        {pages !== undefined && <span className="faint tnum">/ {int(pages)}</span>}
      </label>
      <Button size="sm" variant="ghost" icon disabled={!hasNext} onClick={onNext} aria-label="Next page"><ChevronRight /></Button>
      {fetching && <Spinner />}
      <select className="select pager__size" value={pageSize} onChange={(e) => onPageSize(Number(e.target.value))} aria-label="Rows per page">
        {PAGE_SIZES.map((n) => <option key={n} value={n}>{n} per page</option>)}
      </select>
      <Button size="sm" variant="ghost" onClick={onAll} disabled={!hasNext && offset === 0}>Load all</Button>
    </div>
  );
}

function CardList({ cols, rows, onOpen, hasMore, onMore, loading, rowState }: { cols: GridColumn[]; rows: Cell[][]; onOpen(r: number): void; hasMore: boolean; onMore(): void; loading: boolean; rowState(r: number): string }) {
  const titleIdx = Math.max(0, cols.findIndex((c) => !c.pk && (c.kind === "string" || c.kind === "text")));
  const keyIdx = cols.findIndex((c) => c.pk);
  const detail = cols.map((_, i) => i).filter((i) => i !== titleIdx && i !== keyIdx).slice(0, 4);
  return (
    <div className="cards" onScroll={(e) => {
      const el = e.currentTarget;
      if (hasMore && !loading && el.scrollTop + el.clientHeight > el.scrollHeight - 400) onMore();
    }}>
      {rows.map((row, r) => (
        <button key={r} className={`rowcard rowcard--${rowState(r)}`} onClick={() => onOpen(r)}>
          <div className="rowcard__head">
            <span className="rowcard__title truncate">{cellText(row[titleIdx]) || "—"}</span>
            {keyIdx >= 0 && <span className="rowcard__key mono">#{cellText(row[keyIdx])}</span>}
          </div>
          <dl className="rowcard__fields">
            {detail.map((i) => (
              <div key={i}>
                <dt>{cols[i].name}</dt>
                <dd className="truncate">{row[i] === null ? <span className="c-null">NULL</span> : cellText(row[i]).slice(0, 80)}</dd>
              </div>
            ))}
          </dl>
        </button>
      ))}
      {loading && <div className="cards__more"><Spinner /></div>}
    </div>
  );
}

function RowSheet({ cols, row, editable, onClose, onChange, onDelete }: { cols: GridColumn[]; row?: Cell[]; editable: boolean; onClose(): void; onChange(c: number, v: unknown): void; onDelete?(): void }) {
  const [draft, setDraft] = useState<Record<number, string | null>>({});
  if (!row) return null;
  return (
    <Dialog open onOpenChange={(o) => !o && onClose()} title="Row details"
      footer={
        <>
          {onDelete && <Button variant="ghost" onClick={onDelete}>Delete row</Button>}
          <span className="spacer" />
          <Button onClick={onClose}>Close</Button>
          {editable && Object.keys(draft).length > 0 && (
            <Button variant="primary" onClick={() => { for (const [c, v] of Object.entries(draft)) onChange(Number(c), v); onClose(); }}>Keep changes</Button>
          )}
        </>
      }>
      <div className="rowsheet">
        {cols.map((c, i) => (
          <div key={c.name} className="rowsheet__field">
            <div className="rowsheet__label"><span>{c.name}</span><span className="mono faint">{c.type}</span></div>
            {editable && !c.readOnly ? (
              <textarea className="textarea" rows={1} style={{ minHeight: 38 }} value={draft[i] !== undefined ? draft[i] ?? "" : row[i] === null ? "" : cellText(row[i])}
                placeholder={row[i] === null ? "NULL" : ""} onChange={(e) => setDraft({ ...draft, [i]: e.target.value })} />
            ) : (
              <div className="rowsheet__value">{row[i] === null ? <span className="c-null">NULL</span> : cellText(row[i])}</div>
            )}
          </div>
        ))}
      </div>
    </Dialog>
  );
}



/** The raw condition box: a SQL WHERE, a MongoDB filter or a CouchDB Mango selector. */
function whereHint(dialect: string | undefined, documents: boolean) {
  if (dialect === "couchdb") return { keyword: "SELECTOR", placeholder: `{"status": "paid", "total": {"$gt": 100}}`, tip: "Mango selector (JSON)" };
  if (documents) return { keyword: "FILTER", placeholder: "{ status: 'paid', total: { $gt: 100 } }", tip: "Query filter (shell syntax)" };
  return { keyword: "WHERE", placeholder: "total > 100 AND status = 'paid'", tip: "Raw WHERE condition" };
}
