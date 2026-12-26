import { useEffect, useRef, useState } from 'react';
import { ScrollText, Trash2 } from 'lucide-react';
import { useTranslations } from 'use-intl';
import { useClearLogs } from '@/api/log';
import { SettingKey, useSetSetting, useSettingList } from '@/api/setting';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { toast } from 'sonner';

// SettingLog 提供进程内完成日志的保留条数设置和清空操作。
export function SettingLog() {
    const t = useTranslations('setting');
    const clearLogs = useClearLogs();
    const { data: settings } = useSettingList();
    const setSetting = useSetSetting();
    const [maxFinished, setMaxFinished] = useState('');
    const initialMaxFinished = useRef('');

    useEffect(() => {
        if (!settings) return;
        const setting = settings.find((item) => item.key === SettingKey.LogMaxFinished);
        if (setting) {
            queueMicrotask(() => setMaxFinished(setting.value));
            initialMaxFinished.current = setting.value;
        }
    }, [settings]);

    const handleClearLogs = () => {
        clearLogs.mutate(undefined, {
            onSuccess: () => toast.success(t('log.clearSuccess')),
            onError: () => toast.error(t('log.clearFailed')),
        });
    };

    const handleSaveMaxFinished = () => {
        const value = maxFinished.trim();
        const parsed = Number(value);
        if (!Number.isInteger(parsed) || parsed < 10 || parsed > 200) {
            toast.error(t('log.maxFinished.invalid'));
            setMaxFinished(initialMaxFinished.current);
            return;
        }
        const normalized = String(parsed);
        if (normalized === initialMaxFinished.current) return;
        setSetting.mutate({ key: SettingKey.LogMaxFinished, value: normalized }, {
            onSuccess: () => {
                toast.success(t('saved'));
                initialMaxFinished.current = normalized;
                setMaxFinished(normalized);
            },
        });
    };

    return (
        <div className="space-y-5 rounded-3xl border border-border bg-card p-6">
            <h2 className="flex items-center gap-2 text-lg font-bold text-card-foreground">
                <ScrollText className="size-5" />
                {t('log.title')}
            </h2>
            <div className="flex items-center justify-between gap-4">
                <div className="flex items-center gap-3">
                    <ScrollText className="size-5 text-muted-foreground" />
                    <span className="text-sm font-medium">{t('log.maxFinished.label')}</span>
                </div>
                <Input
                    type="number"
                    min={10}
                    max={200}
                    value={maxFinished}
                    onChange={(e) => setMaxFinished(e.target.value)}
                    onBlur={handleSaveMaxFinished}
                    className="w-48 rounded-xl"
                />
            </div>
            <div className="flex items-center justify-between gap-4">
                <div className="flex items-center gap-3">
                    <Trash2 className="size-5 text-muted-foreground" />
                    <span className="text-sm font-medium">{t('log.clear.label')}</span>
                </div>
                <Button
                    variant="destructive"
                    size="sm"
                    onClick={handleClearLogs}
                    disabled={clearLogs.isPending}
                    className="rounded-xl"
                >
                    {clearLogs.isPending ? t('log.clear.clearing') : t('log.clear.button')}
                </Button>
            </div>
        </div>
    );
}
