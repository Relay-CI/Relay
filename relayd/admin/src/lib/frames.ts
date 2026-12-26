export interface Frame {
  event: string;
  data: string;
}

/** Splits a server-sent event stream into frames, across chunk borders. */
export function createFrameParser(): (chunk: string) => Frame[] {
  let buffer = "";
  return (chunk) => {
    buffer += chunk;
    const parts = buffer.split("\n\n");
    buffer = parts.pop()!;
    const frames: Frame[] = [];
    for (const part of parts) {
      let event = "message";
      const data: string[] = [];
      for (const line of part.split("\n")) {
        if (line.startsWith("event:")) event = line.slice(6).trim();
        else if (line.startsWith("data:")) data.push(line.slice(line[5] === " " ? 6 : 5));
      }
      if (data.length) frames.push({ event, data: data.join("\n") });
    }
    return frames;
  };
}
