// The family's marks, as the pages draw them: Potluck's squat speckled tiffin and Mezze's Press olive on its pick.
// The SVG sources in build/marks/ are the final marks, kept as they were drawn (tiffin.svg and tiffin-flat.svg from
// the tiffin studies, olive.svg the Press study and olive-small.svg its toolbar-size version, clear at 16 px). The
// build writes the inline copies into each home page between its `mark:` markers, the share images and icons are
// drawn from the same files (build/og-assets.mjs), and the built pages' headers use the same functions.
import { readFileSync } from "node:fs";

const read = (name) => readFileSync(new URL(`marks/${name}`, import.meta.url), "utf8").trim();

export const TIFFIN_SVG = read("tiffin.svg");
export const TIFFIN_FLAT_SVG = read("tiffin-flat.svg");
export const OLIVE_SVG = read("olive.svg");
export const OLIVE_SMALL_SVG = read("olive-small.svg");

/** Prefixes every id in an inline SVG, so two copies on one page never share a gradient or clip path. */
function prefixIds(svg, prefix) {
  for (const id of new Set([...svg.matchAll(/id="([^"]+)"/g)].map((m) => m[1]))) {
    svg = svg.replaceAll(`id="${id}"`, `id="${prefix}-${id}"`).replaceAll(`url(#${id})`, `url(#${prefix}-${id})`);
  }
  return svg;
}

/**
 * The tiffin, inline, with its rail, lid and knob grouped (`.t-lid`) so the lid can lift. `prefix` keeps its ids
 * apart from another copy on the page; `cls` is its class besides `tiffin`.
 */
export function tiffinMark(prefix, cls = "mark") {
  let s = prefixIds(TIFFIN_SVG, prefix).replace(
    '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 512 512">',
    `<svg class="${cls} tiffin" viewBox="0 0 512 512" aria-hidden="true" focusable="false">`,
  );
  const lid = s.match(/(<g transform="[^"]+">)(<path d="M152[^>]+\/>)(<path fill="url\(#[^)]+\)" d="M112 193[^>]+\/>)(<circle[^>]+\/>)/);
  if (!lid || !s.startsWith(`<svg class="${cls} tiffin"`)) throw new Error("build/marks/tiffin.svg: the rail, lid and knob are not where marks.mjs expects them");
  return s.replace(lid[0], `${lid[1]}<g class="t-lid">${lid[2]}${lid[3]}${lid[4]}</g>`);
}

/** The Press olive, inline, with its body (everything but the pick) grouped (`.o-body`) so it can slide on the pick. */
export function oliveMark(cls = "mark") {
  let s = OLIVE_SVG.replace(/<svg [^>]+>/, `<svg class="${cls} olive" viewBox="0 0 100 100" aria-hidden="true" focusable="false">`);
  const body = s.indexOf("<path", s.indexOf("<path") + 1);
  if (!s.startsWith(`<svg class="${cls} olive"`) || body < 0) throw new Error("build/marks/olive.svg: the pick and body are not where marks.mjs expects them");
  s = `${s.slice(0, body)}<g class="o-body">${s.slice(body).replace("</svg>", "</g></svg>")}`;
  return s.replace(/\n\s*/g, "");
}

/**
 * A page's SVG tab icon line: the small mark (the flat tiffin, the toolbar olive: no speckle, which muddies at tab
 * size) as a data URI. Base64, so the gradient's url(#id) inside it is never read as a fragment or another request.
 */
export function iconLink(svg) {
  const data = svg.replace(/\n\s*/g, "").replace(/ width="\d+" height="\d+"/, "").replace(/ role="img" aria-label="[^"]*"/, "");
  return `<link rel="icon" type="image/svg+xml" href="data:image/svg+xml;base64,${Buffer.from(data).toString("base64")}">`;
}
export const POTLUCK_ICON_LINK = iconLink(TIFFIN_FLAT_SVG);
export const MEZZE_ICON_LINK = iconLink(OLIVE_SMALL_SVG);

// The gradients the section cuts are filled with (`url(#fg-<name>)`): one smooth gradient per shape, the tiffin's red,
// the lawn's green and the olive's green, and the flat paper, cream and ink tiers.
const GRADS = {
  paper: ["#FBF6EC"],
  cream2: ["#F3E8D5"],
  ink: ["#1F1A14"],
  // The same stops as family.css's --redband, --lawn and --oliveband, so a cut meets its tier in one colour.
  red: ["#8a1d13", "#b8321c .58", "#c4381f"],
  lawn: ["#1f3d1b", "#3c6a24 .55", "#4a7424"],
  oliveband: ["#2b3b18", "#4d6a24 .55", "#5a7323"],
};

/** The hidden <svg> that holds the cut gradients, once per page. */
export function cutDefs(names) {
  const grads = names.map((k) => {
    const stops = GRADS[k].length === 1 ? [GRADS[k][0], GRADS[k][0]] : GRADS[k];
    const st = stops.map((c, i) => {
      const [col, off] = c.split(" ");
      return `<stop offset="${off ?? (i === 0 ? "0" : "1")}" stop-color="${col}"/>`;
    });
    return `<linearGradient id="fg-${k}">${st.join("")}</linearGradient>`;
  });
  return `<svg class="defs" aria-hidden="true" focusable="false"><defs>${grads.join("")}</defs></svg>`;
}

/**
 * A negative-space cut between two sections: section `a` above, `b` below and a tapered paper gap between, like the
 * tiffin's tiers (`tier`) or the olive's swoosh (`swoosh`). The path drawn here is the cut at rest, for 1440 wide;
 * family.js redraws it for the real width and lets it open as it passes.
 */
export function cut(a, b, shape = "tier", flip = false) {
  return `<div class="fcut" data-shape="${shape}"${flip ? " data-flip" : ""} aria-hidden="true"><svg viewBox="0 0 1440 120" preserveAspectRatio="none"><path class="ca" fill="url(#fg-${a})" d="M0 0H1440V58Q720 96 0 40Z"/><path class="cb" fill="url(#fg-${b})" d="M0 120V52Q720 112 1440 76V120Z"/></svg></div>`;
}

/** What each home page's `<!-- mark:<name>:start -->` ... `<!-- mark:<name>:end -->` regions hold. */
export const MARK_REGIONS = {
  potluck: {
    icon: () => POTLUCK_ICON_LINK,
    defs: () => cutDefs(["paper", "cream2", "ink", "red", "lawn"]),
    logo: () => tiffinMark("lg"),
    recipe: () => oliveMark("recipe-olive"),
    foot: () => tiffinMark("ft", "foot-mark"),
  },
  mezze: {
    icon: () => MEZZE_ICON_LINK,
    defs: () => cutDefs(["paper", "cream2", "ink", "oliveband"]),
    logo: () => oliveMark("mark"),
    rail: () => oliveMark("rail-olive"),
    foot: () => oliveMark("foot-mark"),
  },
};

/** `source` with every mark region of `site` rewritten; a region the page lacks fails the build. */
export function writeMarks(source, site, file) {
  for (const [name, markup] of Object.entries(MARK_REGIONS[site])) {
    const re = new RegExp(`(<!-- mark:${name}:start -->)[\\s\\S]*?(<!-- mark:${name}:end -->)`);
    if (!re.test(source)) throw new Error(`${file} has no <!-- mark:${name}:start --> ... <!-- mark:${name}:end --> markers`);
    source = source.replace(re, (_, a, b) => `${a}${markup()}${b}`);
  }
  return source;
}
