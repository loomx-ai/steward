import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { getStatistics, setStatistics } from "@/api/client";
import { SettingsGroup, SettingsRow } from "@/components/patterns/SettingsList";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Switch } from "@/components/ui/switch";
import { useLocale } from "@/i18n/LocaleProvider";

const queryKey = ["statistics"];

export function StatisticsSettings() {
  const { t, formatError } = useLocale();
  const cache = useQueryClient();
  const { data, error } = useQuery({ queryKey, queryFn: getStatistics });
  const save = useMutation({
    mutationFn: setStatistics,
    onMutate: () => cache.cancelQueries({ queryKey }),
    onSuccess: (value) => cache.setQueryData(queryKey, value),
    onError: () => cache.invalidateQueries({ queryKey }),
  });
  if (!data?.available && !error) return null;
  return (
    <SettingsGroup title={t("statistics.privacy")}>
      {(error || save.error) && (
        <Alert variant="destructive">
          <AlertDescription>
            {formatError(error ?? save.error)}
          </AlertDescription>
        </Alert>
      )}
      {data?.available && (
        <SettingsRow
          label={t("statistics.installation")}
          description={t("statistics.detail")}
          control={
            <Switch
              aria-label={t("statistics.installation")}
              checked={data.enabled}
              disabled={save.isPending}
              onCheckedChange={(enabled) =>
                save.mutate({ enabled, features: false })
              }
            />
          }
        />
      )}
      {data?.enabled && (
        <SettingsRow
          label={t("statistics.features")}
          description={t("statistics.featuresDetail")}
          control={
            <Switch
              aria-label={t("statistics.features")}
              checked={data.features}
              disabled={save.isPending}
              onCheckedChange={(features) =>
                save.mutate({ enabled: true, features })
              }
            />
          }
        />
      )}
    </SettingsGroup>
  );
}
