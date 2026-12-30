import { useState } from "react";
import { Link } from "wouter";
import { useQueryClient } from "@tanstack/react-query";
import { ArrowRight, CircleCheck, Copy, FolderOpen, LayoutTemplate, Lock, MoreHorizontal, Pencil, Play, Trash2, Users } from "lucide-react";
import { ApiError, del, patch, post } from "../../lib/api";
import { useConnections, useDriver } from "../../lib/queries";
import { levelNames } from "../../lib/types";
import { ago } from "../../lib/format";
import { toast } from "../../lib/store";
import { go } from "../../lib/nav";
import { Alert, Button, Dialog, EngineBadge, Env, Field, Menu, MenuContent, MenuItem, MenuSep, MenuTrigger, Tip } from "../../components/ui";
import { ENGINE_NAMES, useTemplates, type Change, type Endpoint, type Migration, type Plan, type Template, type TemplateSide } from "./api";
import "./templates.css";

const message = (e: unknown) => (e instanceof ApiError ? e.message : String(e));

export function VisibilityBadge({ t }: { t: Template }) {
  return t.visibility === "team" ? <span className="badge"><Users /> team</span> : <span className="badge"><Lock /> private</span>;
}

/** Why a side of a template can't be used, or "" when it can. */
export function sideProblem(t: Template, role: "source" | "target"): string {
  const s = t[role];
  const other = t.canEdit ? "Choose another one." : `${t.ownerName} or an admin can choose another one.`;
  switch (s.state) {
    case "deleted": return `The ${role} connection was deleted. ${other}`;
    case "no_access": return `You have no access to the ${role} connection. ${t.canEdit ? "Choose another one, or ask for it to be shared with you." : "Ask for it to be shared with you."}`;
    case "read_only": return "You can't write to the target connection. Choose another one, or ask for write access.";
    case "other_engine": return `The ${role} connection is no longer a ${ENGINE_NAMES[s.engine] ?? s.engine} one. Choose another one.`;
    default: return "";
  }
}

/** Someone else's template whose connections are hidden can't be pointed elsewhere, so there is nothing to open. */
export const canOpen = (t: Template) => t.canEdit || ![t.source, t.target].some((s) => s.state === "deleted" || s.state === "no_access");

// ---- List -------------------------------------------------------------------------------

export function TemplateList({ meId }: { meId: string }) {
  const list = useTemplates();
  const [editing, setEditing] = useState<Template | null>(null);
  const [removing, setRemoving] = useState<Template | null>(null);
  if (!list.data?.length) return null;
  return (
    <section className="tpls">
      <h2 className="plantables__title tpls__title"><LayoutTemplate size={16} /> Templates</h2>
      <div className="mhistory__list">
        {list.data.map((t) => <TemplateRow key={t.id} t={t} mine={t.ownerId === meId} onEdit={() => setEditing(t)} onDelete={() => setRemoving(t)} />)}
      </div>
      {editing && <TemplateDialog template={editing} onClose={() => setEditing(null)} />}
      {removing && <DeleteDialog template={removing} onClose={() => setRemoving(null)} />}
    </section>
  );
}

function SideName({ s }: { s: TemplateSide }) {
  const env = useConnections().data?.find((c) => c.id === s.connectionId)?.environment;
  const place = [s.database, s.schema].filter(Boolean).join(".");
  return (
    <span className="tplside">
      <EngineBadge driver={s.engine} size={20} />
      {s.name ? <span className="truncate">{s.name}{place && <span className="faint"> {place}</span>}</span> : <span className="faint truncate">{ENGINE_NAMES[s.engine] ?? s.engine}</span>}
      {env === "production" && <Env env={env} />}
    </span>
  );
}

const RUN_LABEL: Record<Migration["status"], string> = { running: "Running", done: "Done", failed: "Failed", cancelled: "Stopped", interrupted: "Interrupted" };

function TemplateRow({ t, mine, onEdit, onDelete }: { t: Template; mine: boolean; onEdit(): void; onDelete(): void }) {
  const qc = useQueryClient();
  const [busy, setBusy] = useState(false);
  const T = levelNames(useDriver(t.source.engine));
  const problem = sideProblem(t, "source") || sideProblem(t, "target");
  const open = `/migrate?template=${t.id}`;
  const run = async () => {
    setBusy(true);
    try {
      const r = await post<{ id: string }>(`migration-templates/${t.id}/run`, {});
      qc.invalidateQueries({ queryKey: ["migrations"] });
      qc.invalidateQueries({ queryKey: ["migration-templates"] });
      go(`/migrate/${r.id}`);
    } catch (e) {
      if (e instanceof ApiError && e.code === "review_required") {
        toast.info("Nothing has started", e.message.charAt(0).toUpperCase() + e.message.slice(1) + ".");
        go(open);
      } else {
        toast.error("Could not start it", message(e));
      }
    } finally {
      setBusy(false);
    }
  };
  const duplicate = async () => {
    try {
      const cp = await post<Template>(`migration-templates/${t.id}/duplicate`, {});
      qc.invalidateQueries({ queryKey: ["migration-templates"] });
      toast.success("Template duplicated", `“${cp.name}” is yours. Only you can see it.`);
    } catch (e) {
      toast.error("Could not duplicate it", message(e));
    }
  };
  return (
    <article className="tplrow">
      <div className="tplrow__main">
        <div className="tplrow__head">
          {canOpen(t) ? <Link href={open} className="tplrow__name truncate">{t.name}</Link> : <span className="tplrow__name truncate">{t.name}</span>}
          <VisibilityBadge t={t} />
          {!mine && <span className="faint">by {t.ownerName}</span>}
        </div>
        {t.description && <p className="tplrow__desc">{t.description}</p>}
        <div className="tplrow__meta">
          <span className="tplrow__route"><SideName s={t.source} /><ArrowRight size={13} /><SideName s={t.target} /></span>
          <span className="faint">{t.tables} {t.tables === 1 ? T.table : T.tables}</span>
          {t.lastRun && <Link href={`/migrate/${t.lastRun.id}`} className="tplrow__last">{RUN_LABEL[t.lastRun.status]} {ago(t.lastRun.startedAt)}</Link>}
        </div>
        {problem && <p className="tplrow__problem">{problem}</p>}
      </div>
      <div className="tplrow__actions">
        <Tip label="Starts at once if the source hasn't changed and nothing needs confirming. Otherwise it opens the review.">
          <Button size="sm" variant="primary" onClick={run} loading={busy} disabled={!t.canRun}><Play /> Run now</Button>
        </Tip>
        <Button size="sm" onClick={() => go(open)} disabled={!canOpen(t)}><FolderOpen /> Open</Button>
        <Menu>
          <MenuTrigger asChild><Button size="sm" variant="ghost" icon aria-label={`More for ${t.name}`}><MoreHorizontal /></Button></MenuTrigger>
          <MenuContent align="end">
            <MenuItem icon={<Pencil />} onSelect={onEdit} disabled={!t.canEdit}>Edit details…</MenuItem>
            <MenuItem icon={<Copy />} onSelect={duplicate} disabled={!t.canEdit && !t.canRun}>Duplicate</MenuItem>
            <MenuSep />
            <MenuItem icon={<Trash2 />} danger onSelect={onDelete} disabled={!t.canEdit}>Delete…</MenuItem>
          </MenuContent>
        </Menu>
      </div>
    </article>
  );
}

function DeleteDialog({ template, onClose }: { template: Template; onClose(): void }) {
  const qc = useQueryClient();
  const [busy, setBusy] = useState(false);
  const remove = async () => {
    setBusy(true);
    try {
      await del(`migration-templates/${template.id}`);
      qc.invalidateQueries({ queryKey: ["migration-templates"] });
      toast.success("Template deleted");
      onClose();
    } catch (e) {
      toast.error("Could not delete it", message(e));
      setBusy(false);
    }
  };
  return (
    <Dialog open onOpenChange={(o) => !o && onClose()} title={`Delete “${template.name}”?`}
      description={`${template.visibility === "team" ? "Your team will no longer see it. " : ""}Migrations already run from it stay in the history.`}
      footer={<><Button onClick={onClose}>Cancel</Button><Button variant="danger" loading={busy} onClick={remove}>Delete</Button></>} />
  );
}

// ---- Saving -----------------------------------------------------------------------------

/** Saves a reviewed plan as a template, or changes one. Without a plan only the template's details change. */
export function TemplateDialog({ template, reviewed, onClose, onSaved }: {
  template?: Template; reviewed?: { plan: Plan; source: Endpoint; target: Endpoint }; onClose(): void; onSaved?(t: Template): void;
}) {
  const qc = useQueryClient();
  const current = template?.canEdit ? template : undefined;
  const [name, setName] = useState(template?.name ?? "");
  const [description, setDescription] = useState(template?.description ?? "");
  const [visibility, setVisibility] = useState(current?.visibility ?? "private");
  const [newTables, setNewTables] = useState(template?.newTables ?? false);
  const [busy, setBusy] = useState("");
  const [error, setError] = useState("");
  const S = levelNames(useDriver(reviewed?.plan.sourceEngine ?? template?.source.engine));
  const D = levelNames(useDriver(reviewed?.plan.targetEngine ?? template?.target.engine));

  const warning = reviewed && rerunWarning(reviewed.plan, D);

  const save = async (asNew: boolean) => {
    setBusy(asNew ? "new" : "save");
    setError("");
    try {
      const body = { name, description, visibility, newTables, ...reviewed };
      const t = current && !asNew ? await patch<Template>(`migration-templates/${current.id}`, body) : await post<Template>("migration-templates", body);
      qc.invalidateQueries({ queryKey: ["migration-templates"] });
      toast.success(current && !asNew ? "Template updated" : "Template saved", visibility === "team" ? "Visible to your team" : "Only you can see it");
      onSaved?.(t);
      onClose();
    } catch (e) {
      setError(message(e));
      setBusy("");
    }
  };

  return (
    <Dialog open onOpenChange={(o) => !o && onClose()} title={!current ? "Save as template" : reviewed ? "Update template" : "Edit template"}
      description={reviewed ? "Keeps the connections and what you chose here, so you can run it again without setting it up. Passwords stay with the connections." : undefined}
      footer={
        <>
          {current && reviewed && <Button onClick={() => save(true)} loading={busy === "new"} disabled={!name.trim() || !!busy}>Save as new</Button>}
          <span className="spacer" />
          <Button onClick={onClose}>Cancel</Button>
          <Button variant="primary" loading={busy === "save"} disabled={!name.trim() || !!busy} onClick={() => save(false)}>{current && reviewed ? "Update" : "Save"}</Button>
        </>
      }>
      <div className="col gap-4">
        {error && <Alert kind="danger">{error}</Alert>}
        {warning && <Alert kind="warn">{warning}</Alert>}
        <Field label="Name" required><input className="input" value={name} maxLength={200} onChange={(e) => setName(e.target.value)} autoFocus placeholder="Monthly copy for reporting" /></Field>
        <Field label="Description"><textarea className="textarea" rows={2} value={description} maxLength={2000} onChange={(e) => setDescription(e.target.value)} placeholder="What it copies, and when to run it" /></Field>
        <Field label="Who can see it" group help={visibility === "team" ? "To run it, they need access to both connections." : undefined}>
          <div className="segmented">
            <button aria-pressed={visibility === "private"} onClick={() => setVisibility("private")}>Only me</button>
            <button aria-pressed={visibility === "team"} onClick={() => setVisibility("team")}>My team</button>
          </div>
        </Field>
        <label className="check"><input type="checkbox" checked={newTables} onChange={(e) => setNewTables(e.target.checked)} /> Also copy {S.tables} added to the source later</label>
      </div>
    </Dialog>
  );
}

/** What a second run into the same target would run into, or "" when nothing stands in its way. */
function rerunWarning(plan: Plan, D: ReturnType<typeof levelNames>): string {
  const { existing, existingRows, data } = plan.options;
  if (existing === "fail") {
    return `It stops when ${D.aTable} already exists, so a second run into the same target won't get past the first ${D.table}. To rerun it there, choose Replace or Keep in the review first.`;
  }
  if (existing === "replace" || !data) return "";
  if (existingRows === "append") {
    return `A second run into the same target adds the same rows again. ${D.Tables} with a primary key refuse them, and the others end up with every row twice. To refresh the target, choose Replace rows in the review first.`;
  }
  const loop = plan.options.foreignKeys && plan.targetEngine !== "snowflake" ? keyLoop(plan) : []; // Snowflake doesn't enforce its keys
  return loop.length ? `${loop.slice(0, -1).join(", ")} and ${loop[loop.length - 1]} reference each other in a loop, so a second run stops before it replaces any rows. To rerun it, leave out one of the foreign keys between them in the review first.` : "";
}

/** The targets of tables whose copied foreign keys lead back to themselves through other tables, or none. */
function keyLoop(plan: Plan): string[] {
  const tables = new Map(plan.tables.filter((t) => t.include).map((t) => [t.source.name, t]));
  const parents = (name: string) => tables.get(name)!.foreignKeys.filter((fk) => fk.include && fk.refTable !== name && tables.has(fk.refTable)).map((fk) => fk.refTable);
  const above = (name: string) => {
    const seen = new Set<string>();
    for (const next = parents(name); next.length;) {
      const n = next.pop()!;
      if (!seen.has(n)) {
        seen.add(n);
        next.push(...parents(n));
      }
    }
    return seen;
  };
  for (const name of tables.keys()) {
    const up = above(name);
    if (up.has(name)) return [...up].filter((n) => above(n).has(name)).map((n) => tables.get(n)!.target).sort();
  }
  return [];
}

// ---- What changed -------------------------------------------------------------------------

type Edit = (fn: (p: Plan) => void) => void;

export function ChangesPanel({ changes, plan, update }: { changes: Change[]; plan: Plan; update: Edit }) {
  const S = levelNames(useDriver(plan.sourceEngine));
  const D = levelNames(useDriver(plan.targetEngine));
  if (!changes.length) return <p className="tplsame"><CircleCheck /> The source is as it was when the template was saved.</p>;
  return (
    <section className="card tplchanges" aria-label="Changes since the template was saved">
      <h2 className="tplchanges__title">{changes.length} {changes.length === 1 ? "change" : "changes"} since the template was saved</h2>
      <ul>
        {changes.map((c) => (
          <li key={`${c.kind} ${c.table} ${c.name ?? ""}`} className={c.included ? "" : "is-out"}>
            <span className="mono tplchanges__table truncate" title={c.table}>{c.table}</span>
            <span className="tplchanges__what">{describe(c, S.table, D.table)}</span>
            <Fix c={c} plan={plan} update={update} />
          </li>
        ))}
      </ul>
    </section>
  );
}

function describe(c: Change, table: string, targetTable: string) {
  const name = <b className="mono">{c.name}</b>;
  const why = c.reason ? `: ${c.reason}` : "";
  switch (c.kind) {
    case "table_missing": return `This ${table} is no longer on the source, so it isn't copied.`;
    case "table_unreadable": return `This ${table} can't be read, so it isn't copied${why}`;
    case "table_new": return c.included ? `New ${table}, included.` : `New ${table}, left out${why || "."}`;
    case "table_blocked": return `The target can't take this ${table} any more, so it isn't copied${why}`;
    case "column_missing": return <>Column {name} is no longer on the source.</>;
    case "column_new": return <>New column {name} <span className="faint mono">{c.now}</span>, {c.included ? "included." : c.reason ? `left out${why}` : `left out: the ${targetTable} on the target is kept, and may not have it.`}</>;
    case "column_type": return <>Column {name} changed from <span className="mono">{c.was}</span> to <span className="mono">{c.now}</span>. On the target it stays <span className="mono">{c.kept}</span>.</>;
    case "column_nullable": return <>Column {name} can now be NULL on the source, but not on the target.</>;
    case "index_missing": return c.reason ? <>Index {name} is left out{why}</> : <>Index {name} is no longer on the source.</>;
    case "index_new": return <>New index {name}, included.</>;
    case "key_missing": return c.reason ? <>Foreign key {name} is left out{why}</> : <>Foreign key {name} is no longer on the source.</>;
    case "key_new": return <>New foreign key {name}, included.</>;
  }
}

/** The one-click answer to a change, while the plan doesn't have it yet. */
function Fix({ c, plan, update }: { c: Change; plan: Plan; update: Edit }) {
  const t = plan.tables.find((x) => x.source.name === c.table);
  const col = t?.columns.find((x) => x.source === c.name);
  const edit = (fn: (col: Plan["tables"][0]["columns"][0]) => void) => update((p) => {
    const x = p.tables.find((y) => y.source.name === c.table)?.columns.find((y) => y.source === c.name);
    if (x) fn(x);
  });
  if (c.kind === "table_new" && t && !t.include && !c.reason) {
    return <Button size="sm" onClick={() => update((p) => { p.tables.find((x) => x.source.name === c.table)!.include = true; })}>Include it</Button>;
  }
  if (c.kind === "column_new" && col && !c.included && !col.include && !c.reason) {
    return <Button size="sm" onClick={() => edit((x) => { x.include = true; })}>Include it</Button>;
  }
  if (t?.exists && plan.options.existing === "keep") return null; // its columns stay as they are
  if (c.kind === "column_type" && col && c.proposed && col.type === c.kept && c.proposed !== c.kept) {
    return <Button size="sm" onClick={() => edit((x) => { x.type = c.proposed!; })}>Use {c.proposed}</Button>;
  }
  if (c.kind === "column_nullable" && col && !col.nullable) {
    return <Button size="sm" onClick={() => edit((x) => { x.nullable = true; })}>Allow NULL</Button>;
  }
  return null;
}
