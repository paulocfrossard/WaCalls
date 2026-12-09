import { useId, useState } from "react";
import type { KeyboardEvent } from "react";
import { Code2, Copy, Hash } from "lucide-react";
import { toast } from "sonner";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { buildApiSnippet, type SnippetFormat, type SnippetTarget } from "@/lib/api-snippet";
import { getClientId } from "@/lib/client-id";
import { cn } from "@/lib/utils";
import type { SessionInfo } from "@/types/session";

type Props = {
  session: SessionInfo;
  appearance?: "inline" | "icon";
};

type SegmentOption<T extends string> = { value: T; label: string };

function Segmented<T extends string>({
  label,
  value,
  options,
  onChange,
}: {
  label: string;
  value: T;
  options: readonly SegmentOption<T>[];
  onChange: (value: T) => void;
}) {
  return (
    <div className="space-y-1.5">
      <p className="text-xs font-medium uppercase tracking-wide text-muted-foreground">{label}</p>
      <div className="inline-flex rounded-md border border-border bg-muted p-0.5" role="group" aria-label={label}>
        {options.map((option) => (
          <button
            key={option.value}
            type="button"
            aria-pressed={value === option.value}
            onClick={() => onChange(option.value)}
            className={cn(
              "rounded-sm px-3 py-1 text-xs font-medium transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring motion-reduce:transition-none",
              value === option.value
                ? "bg-background text-foreground shadow-sm"
                : "text-muted-foreground hover:text-foreground",
            )}
          >
            {option.label}
          </button>
        ))}
      </div>
    </div>
  );
}

const formats: readonly SegmentOption<SnippetFormat>[] = [
  { value: "curl", label: "curl" },
  { value: "fetch", label: "fetch" },
];

const targets: readonly SegmentOption<SnippetTarget>[] = [
  { value: "session-detail", label: "Session detail" },
  { value: "start-call", label: "Start call" },
];

/** Copy a session ID or an API snippet. Toasts never contain the snippet or a credential. */
export const ApiSnippetButton = ({ session, appearance = "inline" }: Props) => {
  const [open, setOpen] = useState(false);
  const [format, setFormat] = useState<SnippetFormat>("curl");
  const [target, setTarget] = useState<SnippetTarget>("session-detail");
  const [phone, setPhone] = useState("");
  const [clientId, setClientId] = useState("");
  const phoneId = useId();

  if (!session.id || !(session.paired || session.state === "open")) return null;

  const copy = async (text: string, successMessage: string) => {
    try {
      if (navigator.clipboard?.writeText) {
        await navigator.clipboard.writeText(text);
      } else {
        // Fallback for browsers/pages where the async clipboard API is blocked.
        const area = document.createElement("textarea");
        area.value = text;
        area.readOnly = true;
        area.className = "fixed -left-9999px top-0 opacity-0";
        document.body.appendChild(area);
        area.focus();
        area.select();
        const copied = document.execCommand("copy");
        area.remove();
        if (!copied) throw new Error("clipboard unavailable");
      }
      toast.success(successMessage);
    } catch {
      toast.error("Clipboard unavailable — select the text and copy it manually.");
    }
  };

  const snippet = buildApiSnippet({
    sid: session.id,
    target,
    format,
    credential: { mode: "env" },
    clientId: clientId || undefined,
    phone: target === "start-call" ? phone : undefined,
  });

  const onKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    if (event.altKey && event.shiftKey && event.key.toLowerCase() === "c") {
      event.preventDefault();
      void copy(snippet, "API snippet copied");
    }
  };

  const trigger =
    appearance === "icon" ? (
      <Button
        type="button"
        variant="ghost"
        size="icon"
        aria-label="Copy API snippet"
        onClick={(event) => event.stopPropagation()}
        className="text-muted-foreground hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring motion-reduce:transition-none"
      >
        <Code2 className="h-4 w-4" aria-hidden="true" />
      </Button>
    ) : (
      <Button type="button" variant="outline" size="sm" className="motion-reduce:transition-none">
        <Code2 className="h-4 w-4" aria-hidden="true" />
        API snippet
      </Button>
    );

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (next) setClientId(getClientId());
        setOpen(next);
      }}
    >
      <DialogTrigger asChild>{trigger}</DialogTrigger>
      <DialogContent
        className="max-h-[85vh] overflow-y-auto sm:max-w-2xl motion-reduce:transition-none motion-reduce:animate-none"
        onKeyDown={onKeyDown}
      >
        <DialogHeader>
          <DialogTitle>API snippet</DialogTitle>
          <DialogDescription>
            Set <code className="rounded bg-muted px-1 py-0.5 font-mono text-foreground">WACALLS_API_KEY</code>{" "}
            in your environment before running. The key is never placed in the URL or copied text.
          </DialogDescription>
        </DialogHeader>

        <div className="flex flex-wrap gap-6">
          <Segmented label="Format" value={format} options={formats} onChange={setFormat} />
          <Segmented label="Request" value={target} options={targets} onChange={setTarget} />
        </div>

        {target === "start-call" && (
          <div className="space-y-1.5">
            <Label htmlFor={phoneId}>Phone number</Label>
            <Input
              id={phoneId}
              value={phone}
              onChange={(event) => setPhone(event.target.value)}
              placeholder="+5511999999999"
              inputMode="tel"
              autoComplete="off"
            />
            <p className="text-xs text-muted-foreground">
              Used only in the JSON body. No credential is added to the URL.
            </p>
          </div>
        )}

        <pre className="max-h-64 overflow-auto rounded-md border border-border bg-muted p-3 text-xs leading-relaxed text-foreground">
          <code
            tabIndex={0}
            aria-label="API snippet"
            className="block select-text whitespace-pre font-mono focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
          >
            {snippet}
          </code>
        </pre>

        <DialogFooter className="flex-wrap gap-2">
          <Button
            type="button"
            variant="ghost"
            size="sm"
            onClick={() => void copy(session.id, "Session ID copied")}
            className="motion-reduce:transition-none"
          >
            <Hash className="h-4 w-4" aria-hidden="true" />
            Copy session ID
          </Button>
          <Button
            type="button"
            size="sm"
            aria-keyshortcuts="Alt+Shift+C"
            onClick={() => void copy(snippet, "API snippet copied")}
            className="motion-reduce:transition-none"
          >
            <Copy className="h-4 w-4" aria-hidden="true" />
            Copy snippet
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
};
