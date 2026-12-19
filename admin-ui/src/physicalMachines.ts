import type { Machine } from "./machineData";

export type PhysicalMachine = { id: string; name: string; status: string; instances: Machine[] };

/** Group only by a node-proven physical observation. The rows and their
 * canonical instance IDs remain the sole inputs to routes, tasks and actions. */
export function groupPhysicalMachines(machines: readonly Machine[]): PhysicalMachine[] {
  const groups = new Map<string, Machine[]>();
  for (const machine of machines) {
    const key = machine.physicalId ? `physical:${machine.physicalId}` : `instance:${machine.id}`;
    const group = groups.get(key);
    if (group) group.push(machine);
    else groups.set(key, [machine]);
  }
  return [...groups.entries()].map(([id, instances]) => {
    const representative = instances.find(instance => instance.status === "online") ?? instances[0];
    return { id, instances, status: representative.status,
      name: representative.displayAlias || (instances.length > 1 ? representative.hostname || representative.name : representative.name) };
  });
}
