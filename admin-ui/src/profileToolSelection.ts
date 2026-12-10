export function rootSelection(entries: string[] | null | undefined, defaults: string[], eligibleDefaults: string[]): string[] {
  return entries ?? [...defaults, ...eligibleDefaults];
}

export function accessState(targets: string[], entries: string[], target: string, tool: string): boolean {
  return (targets.includes("*") || targets.includes(target)) &&
    (entries.includes("*") || entries.includes(tool) || entries.includes(`${target}/*`) || entries.includes(`${target}/${tool}`));
}

export function changeAccess<T extends { allowed_targets: string[]; allowed_tools: string[] }>(profile: T, target: string, tool: string | null, checked: boolean, tools: string[] = []): T {
  const targetAllowed = profile.allowed_targets.includes("*") || profile.allowed_targets.includes(target);
  if (tool !== null && checked && !targetAllowed && profile.allowed_tools.some((entry) =>
    (!entry.includes("/") && (entry === "*" || entry !== tool)) ||
    (entry.startsWith(`${target}/`) && entry !== `${target}/${tool}`))) {
    throw new Error("Добавление цели откроет другие прежние инструменты; сначала измените прежние разрешения.");
  }
  if (tool !== null && !checked && (profile.allowed_tools.includes("*") || profile.allowed_tools.includes(tool))) {
    throw new Error("Инструмент разрешён прежним общим правилом; измените его в прежних разрешениях.");
  }
  if (tool === null && !checked && targetAllowed && (profile.allowed_tools.includes("*") || tools.some((name) => profile.allowed_tools.includes(name)))) {
    throw new Error("Источник содержит прежние общие разрешения; измените их в прежних разрешениях.");
  }
  return {
    ...profile,
    allowed_targets: checked && !targetAllowed ? [...profile.allowed_targets, target] : profile.allowed_targets,
    allowed_tools: changeSelection(profile.allowed_tools, target, tools, tool, checked),
  };
}

export function selectionState(entries: string[], target: string): "none" | "partial" | "all" {
  if (entries.includes(`${target}/*`)) return "all";
  return entries.some((entry) => entry.startsWith(`${target}/`)) ? "partial" : "none";
}

export function changeSelection(entries: string[], target: string, tools: string[], tool: string | null, checked: boolean): string[] {
  const prefix = `${target}/`;
  if (tool === null) {
    const remaining = entries.filter((entry) => !entry.startsWith(prefix));
    return checked ? [...remaining, `${target}/*`] : remaining;
  }
  let next = entries;
  if (entries.includes(`${target}/*`)) {
    next = [...entries.filter((entry) => entry !== `${target}/*`), ...tools.map((name) => `${target}/${name}`)];
  }
  const entry = `${target}/${tool}`;
  next = next.filter((item) => item !== entry);
  return checked ? [...next, entry] : next;
}

/** Batch current catalog sources with the same exact-target safeguards as a source edit. */
export function changeMachineAccess<T extends { allowed_targets: string[]; allowed_tools: string[] }>(
  profile: T,
  sources: readonly { target: string; tools: readonly string[] }[],
  checked: boolean,
): T {
  return sources.reduce((next, source) => changeAccess(next, source.target, null, checked, [...source.tools]), profile);
}
