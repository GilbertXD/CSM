// Unpinned refreshes must never include the last rendered ID. Keep at most
// one MCP call in flight and supersede its result on user/host selection.
export function createFollower(read, render, fail) {
  let pinned, revision=0, pending=false, busy=false;
  async function refresh() {
    if (busy) { pending=true; return; }
    busy=true;
    try {
      do {
        pending=false;
        const request=revision;
        try {
          const data=await read(pinned);
          if (request===revision) render(data);
        } catch {
          if (request===revision) fail();
        }
      } while (pending);
    } finally { busy=false; }
  }
  return {
    refresh,
    select(id) { pinned=id; revision++; return refresh(); },
    get following() { return pinned===undefined; },
    receive(data) {
      ++revision;
      // An explicitly opened historical result stays pinned. A newly opened
      // current Run follows future launches, including across window reuse.
      pinned=data?.current && data.runs?.[0]?.id!==data.current.id ? data.current.id : undefined;
      if (data) render(data); else fail();
    }
  };
}
