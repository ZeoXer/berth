// berth: a popup (⌘⇧B) listing what berth has deployed, grouped by project,
// with whether each app's source changed since its deployed build. ⌘R (or the
// Redeploy button) rebuilds the selected app from its recorded source and
// replaces its container, keeping its settings. Enter, a double-click or the
// Open button opens its URL. Esc closes.
//
// Start, stop, logs and shells are the Docker mods' job (⌘⇧D); this only does
// what Docker can't know: which deployment is behind its source.
//
// Talks to the `berth` CLI (cmd/berth in the berth repo). A redeploy runs
// detached, so closing the popup doesn't stop it; reopening shows its progress.

import { View, div, svg } from "gpui-kit";
import { v_flex, h_flex, ScrollHandle } from "gpui-base";
import { exec, theme, props, closeOverlay, notify, home, checking, window } from "herdr";

// Windows: where install.ps1 puts the release build.
const BERTH = () => window().platform === "windows"
  ? `${home()}/AppData/Local/berth/berth.exe`
  : `${home()}/andrewyang/berth/bin/berth`;
const ROW = 34;
const HEAD = 30;
const CHROME = 100; // padding, title row and footer around the list
const MIN_H = 200;
const MAX_H = 560; // the overlay itself is capped at 80% of the window (mod.json)
const POLL_MS = 3000;

export default class Berth extends View {
  init(_props, cx) {
    this.projects = null; // null until the first load
    this.error = "";
    this.message = null; // { text, level }
    this.at = 0; // index into rows() of the selected service
    this.last = {}; // "project/service" -> last seen redeploy state, to notice when one finishes
    this.scroll = ScrollHandle.new();
    this.handle = cx.focus_handle();
    this.handle.focus();
    cx.timer.after(400, () => this.handle.focus());
    if (checking()) return;
    this.load(cx);
    cx.timer.every(POLL_MS, (cx) => this.load(cx));
  }

  load(cx) {
    if (this.loading) return;
    this.loading = true;
    cx.spawn(async (cx) => {
      try {
        const r = await exec(BERTH(), ["status", "--json"], { timeout: 30000 });
        if (r.code !== 0) {
          this.error = (r.stderr || "berth status failed").trim();
        } else {
          this.error = "";
          this.projects = JSON.parse(r.stdout).projects;
          this.watchFinished();
        }
      } catch (e) {
        this.error = String(e?.message ?? e);
      } finally {
        this.loading = false;
      }
      cx.notify();
    });
  }

  // Posts a notification when a redeploy that was running finishes.
  watchFinished() {
    for (const p of this.projects) {
      for (const s of p.services) {
        const key = `${p.name}/${s.service}`;
        const now = s.redeploy?.state;
        if (this.last[key] === "running" && now && now !== "running") {
          if (now === "ok") {
            notify({ title: `${key} redeployed`, body: s.public_url || "", level: "success" });
          } else {
            notify({ title: `${key} redeploy failed`, body: s.redeploy.error || "", level: "error" });
          }
        }
        this.last[key] = now;
      }
    }
  }

  // Selectable rows: every service, in project order.
  rows() {
    const out = [];
    for (const p of this.projects ?? []) for (const s of p.services) out.push({ project: p.name, s });
    return out;
  }

  // The first row of the project that row `i` belongs to.
  firstOf(i) {
    const rows = this.rows();
    return rows.find((r) => r.project === rows[i].project);
  }

  close() {
    closeOverlay(props().overlay);
  }

  canRedeploy(s) {
    return s.kind === "app" && !!s.source && s.redeploy?.state !== "running";
  }

  redeploy(row, cx) {
    if (!row) return;
    const { project, s } = row;
    const key = `${project}/${s.service}`;
    if (s.kind !== "app") {
      this.message = { text: `${key} is a database; only apps are redeployed`, level: "error" };
    } else if (!s.source) {
      this.message = { text: `${key} was deployed before berth recorded sources: deploy it once with the agent`, level: "error" };
    } else if (s.redeploy?.state === "running") {
      this.message = { text: `${key} is already redeploying`, level: "info" };
    } else {
      this.message = { text: `Redeploying ${key}…`, level: "info" };
      s.redeploy = { state: "running" }; // shown at once; the next load confirms it
      this.last[key] = "running";
      cx.spawn(async (cx) => {
        try {
          const r = await exec(BERTH(), ["redeploy", "--detach", "--json", project, s.service], { timeout: 15000 });
          if (r.code !== 0) {
            this.message = { text: (r.stderr || "berth redeploy failed").trim(), level: "error" };
            this.last[key] = undefined;
          }
        } catch (e) {
          this.message = { text: String(e?.message ?? e), level: "error" };
        }
        this.load(cx);
        cx.notify();
      });
    }
    cx.notify();
  }

  openURL(row, cx) {
    const url = row?.s.public_url;
    if (!url) return;
    cx.spawn(async () => {
      const p = window().platform;
      const [cmd, args] = p === "macos" ? ["open", [url]]
        : p === "windows" ? ["cmd", ["/c", "start", "", url]]
        : ["xdg-open", [url]];
      try { await exec(cmd, args, { timeout: 5000 }); } catch {}
    });
  }

  // ---------------------------------------------------------------- drawing

  badge(t, s) {
    let text, color;
    if (s.redeploy?.state === "running") return null; // the spinner says it
    if (s.kind !== "app") [text, color] = [s.db_type || "database", t.dim];
    else if (!s.source) [text, color] = ["source not recorded", t.dim];
    else if (s.source.state === "changed") [text, color] = ["source changed", t.ansi3];
    else if (s.source.state === "current") [text, color] = ["up to date", t.ansi2];
    else [text, color] = ["unknown", t.dim];
    return div().flex_none().px(6).py(1).rounded(4).bg(t.raised).text_size(10.5).text_color(color).child(text);
  }

  dot(t, s) {
    const color = s.state === "running" ? t.ansi2 : s.state === "restarting" ? t.ansi3 : t.dim;
    return div().w(12).flex_none().text_color(color).child(s.state === "running" ? "●" : "■");
  }

  button(t, id, text, onClick) {
    return div().id(id).px(8).py(3).rounded(6).text_size(11.5)
      .text_color(t.foreground).bg(t.raised).cursor_pointer()
      .hover((st) => st.bg(t.selected))
      .on_mouse_down("left", (_e, cx) => cx.stop_propagation())
      .on_click((_e, cx) => onClick(cx))
      .child(text);
  }

  detail(t, s) {
    if (s.redeploy?.state === "failed") {
      return div().truncate().text_size(11).text_color(t.ansi1).child(`Last redeploy failed: ${s.redeploy.error || ""}`);
    }
    if (s.kind === "app" && s.source?.state === "changed" && s.source.detail) {
      return div().truncate().text_size(11).text_color(t.dim).child(s.source.detail);
    }
    return null;
  }

  serviceRow(t, row, i, selected) {
    const { s } = row;
    const on = row === selected;
    const running = s.redeploy?.state === "running";
    const detail = this.detail(t, s);
    return v_flex()
      .id(`b-${row.project}-${s.service}`)
      .mx(4).px(10).py(6).min_h(ROW).flex_none().rounded(7).justify_center()
      .cursor_pointer()
      .when(on, (el) => el.bg(t.hover))
      .hover((st) => st.bg(t.hover))
      .on_click((e, cx) => {
        this.at = i;
        if (e.click_count >= 2) this.openURL(row, cx);
        cx.notify();
      })
      .child(
        h_flex().gap(10).items_center()
          .child(this.dot(t, s))
          .child(div().flex_none().text_color(t.foreground).font_semibold().child(s.service))
          .child(div().flex_1().min_w(0).truncate().text_size(11.5).text_color(t.dim).child(s.public_url || ""))
          .when(running, (el) => el
            .child(svg("mods/workspace-chrome/spinner.svg").size(12).flex_none().text_color(t.working).spin(900))
            .child(div().flex_none().text_size(11.5).text_color(t.working).child("Redeploying…")))
          .when(!running, (el) => el.child(this.badge(t, s)))
          .when(on && !!s.public_url, (el) =>
            el.child(this.button(t, "b-open", "Open", (cx) => this.openURL(row, cx))))
          .when(on && this.canRedeploy(s), (el) =>
            el.child(this.button(t, "b-redeploy", "Redeploy", (cx) => this.redeploy(row, cx)))),
      )
      .when(!!detail, (el) => el.child(h_flex().pl(22).child(detail)));
  }

  render() {
    const t = theme();
    const rows = this.rows();
    this.at = Math.max(0, Math.min(this.at, rows.length - 1));
    const sel = rows[this.at];
    const msgColor = { info: t.muted, ok: t.ansi2, error: t.ansi1 };

    let body;
    let listH = 0;
    if (this.error) {
      body = div().px(10).py(12).text_color(t.ansi1).child(`berth isn't reachable: ${this.error}`);
    } else if (this.projects === null) {
      body = div().px(10).py(12).text_color(t.dim).child("Loading…");
    } else if (!rows.length) {
      body = div().px(10).py(12).text_color(t.dim).child("Nothing deployed with berth.");
    } else {
      const children = [];
      this.childOf = []; // row index -> child index in the list (project headers are children too)
      let i = 0;
      for (const p of this.projects) {
        const changed = p.services.filter((s) => s.source?.state === "changed").length;
        children.push(
          h_flex().id(`bp-${p.name}`).h(HEAD).flex_none().px(14).gap(8).items_center()
            .child(div().text_size(11.5).font_semibold().text_color(t.muted).child(p.name))
            .when(changed > 0, (el) => el.child(div().text_size(10.5).text_color(t.ansi3).child(`${changed} changed`))),
        );
        listH += HEAD;
        for (const _s of p.services) {
          this.childOf[i] = children.length;
          children.push(this.serviceRow(t, rows[i], i, sel));
          listH += ROW + 2 + (this.detail(t, rows[i].s) ? 16 : 0);
          i++;
        }
      }
      body = v_flex().id("b-list").size_full().min_h(0).overflow_y_scrollbar().track_scroll(this.scroll).children(children);
    }

    return v_flex()
      .id("berth")
      .track_focus(this.handle)
      // As tall as the list needs (between MIN_H and MAX_H); longer lists scroll
      .w_full().h(Math.max(MIN_H, Math.min(MAX_H, listH + CHROME))).p(18).gap(10).bg(t.popover).text_size(13)
      .on_key_down((e, cx) => {
        const k = e.key;
        const ctrl = e.modifiers.platform || e.modifiers.control;
        if (k === "escape") return this.close();
        if ((k === "down" || k === "up") && rows.length) {
          this.at = (this.at + (k === "down" ? 1 : rows.length - 1)) % rows.length;
          // keep the selection in view; reveal the project header above a project's first row
          const c = this.childOf?.[this.at];
          if (c !== undefined) this.scroll.scroll_to_item(this.rows()[this.at] === this.firstOf(this.at) ? c - 1 : c);
        } else if (k === "enter") this.openURL(sel, cx);
        else if (ctrl && k === "r") this.redeploy(sel, cx);
        else return;
        cx.stop_propagation();
        cx.notify();
      })
      .child(
        h_flex().items_center().gap(8)
          .child(div().text_size(15).font_semibold().text_color(t.foreground).child("berth"))
          .child(div().flex_1())
          .child(div().id("b-esc").px(6).py(2).rounded(5).text_size(11).text_color(t.dim).cursor_pointer()
            .hover((st) => st.bg(t.hover).text_color(t.foreground)).on_click(() => this.close()).child("Esc")),
      )
      .child(v_flex().flex_1().min_h(0).child(body))
      .child(
        h_flex().items_center().gap(10).pt(4).border_t(1).border_color(t.border).text_size(11).text_color(t.dim)
          .child(div().flex_1().truncate().when(!!this.message, (d) => d.text_color(msgColor[this.message.level])).child(
            this.message ? this.message.text : "⌘R redeploy · ↵ open URL · ↑↓ choose",
          )),
      );
  }
}
