/** n with one after it where n is 1, and with many otherwise: "1 sandbox", "2 sandboxes". */
export function count(n: number, one: string, many: string): string {
  return `${n} ${n === 1 ? one : many}`;
}
