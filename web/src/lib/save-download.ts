type SavePicker = (options: { suggestedName: string }) => Promise<FileSystemFileHandle>;
export type DownloadSink = (chunk: Uint8Array) => Promise<void>;

// Open the picker during the user's click. Await each destination write so
// fast sources cannot outrun a slow disk. Only publish the file on success.
export async function saveDownload(name: string, receive: (write: DownloadSink) => Promise<void>, signal: AbortSignal) {
  const win = window as Window & { showSaveFilePicker?: SavePicker };
  if (win.showSaveFilePicker) {
    let handle: FileSystemFileHandle | undefined;
    try { handle = await win.showSaveFilePicker({ suggestedName: name }); }
    catch (error) {
      if (!(error instanceof DOMException && error.name === "SecurityError")) throw error;
      // Embedded consoles can expose the picker but disallow opening it.
    }
    if (handle) {
      signal.throwIfAborted();
      const file = await handle.createWritable();
      try {
        await receive(chunk => file.write(chunk));
        signal.throwIfAborted();
        await file.close();
      } catch (error) { await file.abort().catch(() => {}); throw error; }
      return;
    }
  }
  // Let the browser back the Blob itself, rather than retaining each chunk
  // on the JavaScript heap until the last byte arrives.
  const { readable, writable } = new TransformStream<Uint8Array, Uint8Array>();
  const writer = writable.getWriter();
  async function collect() {
    try {
      await receive(chunk => writer.write(chunk));
      signal.throwIfAborted();
      await writer.close();
    } catch (error) { await writer.abort(error).catch(() => {}); throw error; }
    finally { writer.releaseLock(); }
  }
  const [blob] = await Promise.all([new Response(readable).blob(), collect()]);
  signal.throwIfAborted();
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url; a.download = name; a.click();
  window.setTimeout(() => URL.revokeObjectURL(url), 30000);
}
