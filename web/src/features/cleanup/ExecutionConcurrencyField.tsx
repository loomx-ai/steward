import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { useLocale } from "@/i18n/LocaleProvider";

export const defaultExecutionConcurrency = "20";

export function parseExecutionConcurrency(value: string) {
  if (!/^\d+$/.test(value)) return null;
  const parsed = Number(value);
  return Number.isInteger(parsed) && parsed >= 1 && parsed <= 100
    ? parsed
    : null;
}

function clampExecutionConcurrency(value: string) {
  if (value === "") return value;
  const parsed = Number(value);
  if (parsed === Number.POSITIVE_INFINITY) return "100";
  if (parsed === Number.NEGATIVE_INFINITY) return "1";
  if (Number.isNaN(parsed)) return defaultExecutionConcurrency;
  return String(Math.min(100, Math.max(1, Math.trunc(parsed))));
}

export function ExecutionConcurrencyField({
  id,
  value,
  onChange,
  compact = false,
}: {
  id: string;
  value: string;
  onChange: (value: string) => void;
  compact?: boolean;
}) {
  const { t } = useLocale();
  const descriptionID = `${id}-description`;
  return (
    <div
      className={
        compact
          ? "grid grid-cols-[1fr_auto] items-center gap-x-2 gap-y-1 sm:grid-cols-[auto_1fr_auto]"
          : "space-y-2"
      }
    >
      <Label htmlFor={id}>{t("cleanup.concurrency")}</Label>
      <Input
        id={id}
        type="number"
        className={
          compact
            ? "col-start-2 row-span-2 row-start-1 w-20 sm:col-start-3 sm:row-span-1"
            : undefined
        }
        inputMode="numeric"
        min={1}
        max={100}
        step={1}
        value={value}
        aria-describedby={descriptionID}
        onBlur={() => {
          if (value === "") onChange(defaultExecutionConcurrency);
        }}
        onChange={(event) =>
          onChange(clampExecutionConcurrency(event.target.value))
        }
      />
      <p
        id={descriptionID}
        className={
          compact
            ? "col-start-1 row-start-2 text-xs text-muted-foreground sm:col-start-2 sm:row-start-1"
            : "text-xs text-muted-foreground"
        }
      >
        {t("cleanup.concurrencyRange")}
      </p>
    </div>
  );
}
