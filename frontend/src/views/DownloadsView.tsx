import React, { useState } from 'react';
import { Tabs, Progress, Button, Space, Tag, Empty, Tooltip, Alert } from 'antd';
import {
  FolderOpenOutlined,
  CloseCircleOutlined,
  CheckCircleOutlined,
  SyncOutlined,
  PlayCircleOutlined,
  ReloadOutlined,
  DeleteOutlined,
  WarningOutlined
} from '@ant-design/icons';
import { DownloadTask, TaskAction } from '../types/music';
import { CoverAvatar } from '../components/CoverAvatar';

interface DownloadsViewProps {
  tasks: DownloadTask[];
  onTaskAction: (action: TaskAction, id: string) => void;
  onOpenFolder: (path?: string) => void;
  onClearCompleted: () => void;
}

function formatBytes(bytes: number): string {
  if (bytes <= 0) return '0 B';
  const k = 1024;
  const sizes = ['B', 'KB', 'MB', 'GB'];
  const i = Math.floor(Math.log(bytes) / Math.log(k));
  return `${(bytes / Math.pow(k, i)).toFixed(2)} ${sizes[i]}`;
}

/** 进度条颜色：暂停灰、失败红、运行蓝 */
function progressStatus(status: DownloadTask['status']): 'exception' | 'normal' | 'success' | 'active' {
  if (status === 'error') return 'exception';
  if (status === 'paused') return 'normal';
  if (status === 'completed') return 'success';
  return 'active';
}

const qualityClass = (quality: string): string =>
  quality === 'flac' ? 'flac' : quality === '320k' ? '320' : '128';

export const DownloadsView: React.FC<DownloadsViewProps> = ({
  tasks,
  onTaskAction,
  onOpenFolder,
  onClearCompleted
}) => {
  const [activeTab, setActiveTab] = useState<'active' | 'completed' | 'all'>('active');

  // 暂停与失败也算「未完成」，否则暂停后的任务会从界面消失
  const activeTasks = tasks.filter(
    (t) =>
      t.status === 'downloading' ||
      t.status === 'pending' ||
      t.status === 'tagging' ||
      t.status === 'paused' ||
      t.status === 'error'
  );
  const completedTasks = tasks.filter((t) => t.status === 'completed');

  const renderActions = (t: DownloadTask) => (
    <Space size={4}>
      {(t.status === 'downloading' || t.status === 'pending' || t.status === 'tagging') && (
        <Tooltip title="暂停（保留断点）">
          <Button
            type="text"
            size="small"
            icon={<CloseCircleOutlined />}
            onClick={() => onTaskAction('cancel', t.id)}
          />
        </Tooltip>
      )}
      {t.status === 'paused' && (
        <Tooltip title="从断点继续">
          <Button
            type="text"
            size="small"
            style={{ color: '#0284c7' }}
            icon={<PlayCircleOutlined />}
            onClick={() => onTaskAction('resume', t.id)}
          />
        </Tooltip>
      )}
      {t.status === 'error' && (
        <Tooltip title="重新下载">
          <Button
            type="text"
            size="small"
            style={{ color: '#0284c7' }}
            icon={<ReloadOutlined />}
            onClick={() => onTaskAction('retry', t.id)}
          />
        </Tooltip>
      )}
      {t.status !== 'downloading' && t.status !== 'tagging' && (
        <Tooltip title="删除任务记录">
          <Button
            type="text"
            size="small"
            danger
            icon={<DeleteOutlined />}
            onClick={() => onTaskAction('remove', t.id)}
          />
        </Tooltip>
      )}
    </Space>
  );

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      {/* 顶部控制栏 */}
      <div
        style={{
          display: 'flex',
          alignItems: 'center',
          justifyContent: 'space-between',
          background: '#ffffff',
          padding: '16px 20px',
          borderRadius: 14,
          border: '1px solid #e2e8f0',
          boxShadow: '0 1px 3px rgba(0, 0, 0, 0.04)'
        }}
      >
        <Tabs
          activeKey={activeTab}
          onChange={(k) => setActiveTab(k as any)}
          style={{ marginBottom: -16 }}
          items={[
            {
              key: 'active',
              label: `未完成 (${activeTasks.length})`
            },
            {
              key: 'completed',
              label: `已完成 (${completedTasks.length})`
            },
            {
              key: 'all',
              label: `全部任务 (${tasks.length})`
            }
          ]}
        />

        <Space>
          {completedTasks.length > 0 && activeTab === 'completed' && (
            <Button size="middle" onClick={onClearCompleted}>
              清空记录
            </Button>
          )}
          <Button
            type="primary"
            icon={<FolderOpenOutlined />}
            style={{ background: '#0284c7', border: 'none', borderRadius: 6 }}
            onClick={() => onOpenFolder()}
          >
            打开下载目录
          </Button>
        </Space>
      </div>

      {/* 未完成任务 */}
      {activeTab === 'active' && (
        <div>
          {activeTasks.length === 0 ? (
            <Empty
              image={Empty.PRESENTED_IMAGE_SIMPLE}
              description={<span style={{ color: '#94a3b8' }}>当前暂无进行中的下载任务</span>}
              style={{ padding: '60px 0' }}
            />
          ) : (
            activeTasks.map((t) => (
              <div key={t.id} className="task-card">
                <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', marginBottom: 10 }}>
                  <div style={{ display: 'flex', alignItems: 'center', gap: 14 }}>
                    <div style={{ position: 'relative', width: 44, height: 44 }}>
                      <CoverAvatar src={t.song?.cover} size={44} />
                    </div>

                    <div>
                      <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                        <span style={{ fontWeight: 600, color: '#0f172a', fontSize: 14 }}>{t.song?.name || '未知曲目'}</span>
                        <span className={`quality-badge quality-${qualityClass(t.quality)}`}>
                          {t.quality.toUpperCase()}
                        </span>
                        {t.status === 'tagging' && <Tag color="processing" icon={<SyncOutlined spin />}>嵌入封面标签</Tag>}
                        {t.status === 'paused' && <Tag>已暂停</Tag>}
                        {t.status === 'error' && <Tag color="error" icon={<WarningOutlined />}>失败</Tag>}
                      </div>
                      <div style={{ color: '#64748b', fontSize: 12, marginTop: 2 }}>
                        {t.song?.singer} · {t.song?.album || '未知专辑'}
                      </div>
                    </div>
                  </div>

                  <div style={{ textAlign: 'right' }}>
                    <div style={{ fontSize: 13, fontWeight: 700, color: t.status === 'error' ? '#dc2626' : '#0284c7' }}>
                      {t.speed || '0 KB/s'}
                    </div>
                    <div style={{ fontSize: 12, color: '#94a3b8' }}>
                      {formatBytes(t.downloadedBytes)} / {t.totalBytes > 0 ? formatBytes(t.totalBytes) : '未知'}
                    </div>
                  </div>
                </div>

                <div style={{ display: 'flex', alignItems: 'center', gap: 14 }}>
                  <div style={{ flex: 1 }}>
                    <Progress
                      percent={Math.floor(t.progress)}
                      size="small"
                      status={progressStatus(t.status)}
                      strokeColor={{ '0%': '#38bdf8', '100%': '#0284c7' }}
                    />
                  </div>
                  {renderActions(t)}
                </div>

                {t.status === 'error' && t.errorMsg && (
                  <Alert
                    type="error"
                    showIcon
                    style={{ marginTop: 10 }}
                    message={<span style={{ fontSize: 12 }}>{t.errorMsg}</span>}
                  />
                )}
              </div>
            ))
          )}
        </div>
      )}

      {/* 已完成 */}
      {activeTab === 'completed' && (
        <div>
          {completedTasks.length === 0 ? (
            <Empty
              image={Empty.PRESENTED_IMAGE_SIMPLE}
              description={<span style={{ color: '#94a3b8' }}>暂无已完成的下载</span>}
              style={{ padding: '60px 0' }}
            />
          ) : (
            completedTasks.map((t) => (
              <div key={t.id} className="task-card">
                <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between' }}>
                  <div style={{ display: 'flex', alignItems: 'center', gap: 14 }}>
                    <CoverAvatar src={t.song?.cover} size={44} />

                    <div>
                      <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                        <span style={{ fontWeight: 600, color: '#0f172a', fontSize: 14 }}>{t.song?.name}</span>
                        <span className={`quality-badge quality-${qualityClass(t.quality)}`}>
                          {t.quality.toUpperCase()}
                        </span>
                        <Tag color="success" icon={<CheckCircleOutlined />}>已完成</Tag>
                      </div>
                      <div style={{ color: '#64748b', fontSize: 12, marginTop: 2 }}>
                        {t.song?.singer} · 文件大小: {formatBytes(t.totalBytes || t.downloadedBytes)}
                      </div>
                    </div>
                  </div>

                  <Space>
                    <Button
                      size="small"
                      icon={<FolderOpenOutlined />}
                      onClick={() => onOpenFolder(t.savePath)}
                    >
                      定位文件
                    </Button>
                    {renderActions(t)}
                  </Space>
                </div>
              </div>
            ))
          )}
        </div>
      )}

      {/* 全部任务 */}
      {activeTab === 'all' && (
        <div>
          {tasks.length === 0 ? (
            <Empty
              image={Empty.PRESENTED_IMAGE_SIMPLE}
              description={<span style={{ color: '#94a3b8' }}>还没有任何下载任务</span>}
              style={{ padding: '60px 0' }}
            />
          ) : (
            tasks.map((t) => (
              <div key={t.id} className="task-card">
                <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between' }}>
                  <div style={{ display: 'flex', alignItems: 'center', gap: 12 }}>
                    <span style={{ fontWeight: 600, color: '#0f172a' }}>{t.song?.name}</span>
                    <Tag
                      color={
                        t.status === 'completed'
                          ? 'success'
                          : t.status === 'error'
                            ? 'error'
                            : t.status === 'paused'
                              ? 'default'
                              : 'processing'
                      }
                    >
                      {t.status === 'paused' ? '已暂停' : t.status === 'error' ? '失败' : t.status}
                    </Tag>
                    <span style={{ fontSize: 12, color: '#94a3b8' }}>
                      {formatBytes(t.downloadedBytes)}
                      {t.totalBytes > 0 ? ` / ${formatBytes(t.totalBytes)}` : ''}
                    </span>
                  </div>
                  <Space>
                    {t.savePath && t.status === 'completed' && (
                      <Button size="small" onClick={() => onOpenFolder(t.savePath)}>
                        查看文件
                      </Button>
                    )}
                    {renderActions(t)}
                  </Space>
                </div>
              </div>
            ))
          )}
        </div>
      )}
    </div>
  );
};
