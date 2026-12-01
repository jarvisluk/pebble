import React, { useEffect, useRef } from 'react';
import type { BotStatus } from '../types';
import { botColor } from '../lib/theme';
import { pebbleFrame, pebbleParams, registerPebbleAvatar, resolvePebbleSeed } from '../lib/pebbleAvatar';

interface BotAvatarProps {
  id: string;
  bots: BotStatus[];
  avatar?: string;
  color?: string;
  className?: string;
  busy?: boolean;
  subBot?: boolean;
  parentBotId?: string;
}

export const BotAvatar: React.FC<BotAvatarProps> = ({
  id,
  bots,
  avatar,
  color: overrideColor,
  className = '',
  busy = false,
  subBot = false,
  parentBotId,
}) => {
  const found = bots.find((b) => b.id === id);
  const rawAvatar = avatar !== undefined ? avatar : found?.avatar;
  const seed = resolvePebbleSeed(id, rawAvatar);
  const colorTarget = subBot && parentBotId ? parentBotId : id;
  const color = botColor(colorTarget, bots, overrideColor);

  const wrapRef = useRef<HTMLDivElement>(null);
  const fxRef = useRef<SVGGElement>(null);
  const bodyRef = useRef<SVGGElement>(null);
  const pathRef = useRef<SVGPathElement>(null);
  const eyeLRef = useRef<SVGRectElement>(null);
  const eyeRRef = useRef<SVGRectElement>(null);
  const handleRef = useRef<ReturnType<typeof registerPebbleAvatar> | null>(null);

  const params = pebbleParams(seed);
  const initialFrame = pebbleFrame(params, 0, busy, undefined, subBot);

  useEffect(() => {
    const el = wrapRef.current;
    const fxGroup = fxRef.current;
    const bodyGroup = bodyRef.current;
    const pathEl = pathRef.current;
    const eyeL = eyeLRef.current;
    const eyeR = eyeRRef.current;
    if (!el || !fxGroup || !bodyGroup || !pathEl || !eyeL || !eyeR) return;

    const handle = registerPebbleAvatar({
      el,
      fxGroup,
      bodyGroup,
      pathEl,
      eyeL,
      eyeR,
      params,
      color,
      busy,
      subBot,
    });
    handleRef.current = handle;
    return () => {
      handle.destroy();
      handleRef.current = null;
    };
  }, [seed]);

  useEffect(() => {
    if (!handleRef.current) return;
    handleRef.current.update(params, color, busy, subBot);
  }, [params, color, busy, subBot]);

  const eyeFill = subBot ? color : 'var(--eye)';
  const eyeOpacity = subBot ? (busy ? 1 : 0.9) : undefined;

  return (
    <div ref={wrapRef} data-bot-id={id} className={`av${subBot ? ' is-subbot' : ''} ${className}`.trim()}>
      <svg viewBox="0 0 100 100" aria-hidden="true">
        <g ref={fxRef}>
          <g ref={bodyRef} transform={`rotate(${initialFrame.bodyRotDeg.toFixed(1)} 50 50)`}>
            <path
              ref={pathRef}
              d={initialFrame.pathD}
              fill={color}
              fillOpacity={subBot ? (busy ? 0.22 : 0.15) : undefined}
              stroke={subBot ? color : undefined}
              strokeOpacity={subBot ? (busy ? 1 : 0.88) : undefined}
              strokeWidth={subBot ? 8 : undefined}
              strokeLinecap={subBot ? 'round' : undefined}
              strokeLinejoin={subBot ? 'round' : undefined}
              strokeDasharray={subBot && !busy ? '17 11' : undefined}
            />
          </g>
          <rect
            ref={eyeLRef}
            x={initialFrame.eyes[0].x}
            y={initialFrame.eyes[0].y}
            width={initialFrame.eyes[0].width}
            height={initialFrame.eyes[0].height}
            rx={initialFrame.eyes[0].rx}
            transform={`rotate(${initialFrame.eyes[0].lean} ${initialFrame.eyes[0].cx} ${initialFrame.eyes[0].cy})`}
            fill={eyeFill}
            fillOpacity={eyeOpacity}
          />
          <rect
            ref={eyeRRef}
            x={initialFrame.eyes[1].x}
            y={initialFrame.eyes[1].y}
            width={initialFrame.eyes[1].width}
            height={initialFrame.eyes[1].height}
            rx={initialFrame.eyes[1].rx}
            transform={`rotate(${initialFrame.eyes[1].lean} ${initialFrame.eyes[1].cx} ${initialFrame.eyes[1].cy})`}
            fill={eyeFill}
            fillOpacity={eyeOpacity}
          />
        </g>
      </svg>
      {busy && !subBot && <span className="busy" />}
    </div>
  );
};
