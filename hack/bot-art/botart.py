import base64
import os
import sys

ART, OUT = sys.argv[1], sys.argv[2]

FIN = 'M2 37.5C8 32.5 14 30 20.5 28.2C25.5 26.8 27.5 23 30 18.5C33.5 12.5 37.5 9 41.6 8.1C43.2 7.8 43.9 9.2 43.1 10.4C40.8 13.8 39.4 17.5 39.3 22.5C39.3 27.5 40.5 30.6 43.6 32.2C48.5 34.5 53.5 37 58 42C52 40.2 47 40.2 41.5 42.4C37 44.3 33.5 45.6 30.5 45.6C25 45.6 21.5 42.4 16 40.9C12 39.9 7 40.2 2 40.8Z'
CUT = 'M11.5 37C13 34 18 33 22 33.6C26.5 34.2 30.5 36.8 31.8 39.6C32.6 41.6 31 43.4 28 43.3C25 43.2 22 41.8 19.5 40.3C17 38.9 14 39 11.5 37Z'
WAVES = 'M0 44.5C7 43.5 12 43.5 16 44.5C21 45.8 25 49 30 50.5C34 51.6 38 51.5 42 50.7C46 50 49 50.2 52 52L64 58V64H0ZM30.5 49C35 48.6 39 46.6 42.5 45.2C46 44 50 44 53 45L60 47.5V51C57 50 54 49.2 51 48.8C47.5 48.3 44 49 40.5 49.4C37 49.7 33.5 49.8 30.5 49Z'

THEMES = {
    'dark': dict(bg='#0b0b0c', line='#353539', ink='#f4f4f5', sub='#a1a1a9', live='#4cb8f5', idle='#a1a1a9', need='#f5b544', fail='#f87171'),
    'light': dict(bg='#ffffff', line='#d4d4d8', ink='#0b0b0c', sub='#4b4c52', live='#0369a1', idle='#4b4c52', need='#b45309', fail='#b91c1c'),
}

STATES = {
    'live': ('LIVE', 'live', True, 'Orka is working'),
    'queued': ('QUEUED', 'idle', False, 'Orka has this queued'),
    'waiting': ('WAITING', 'idle', True, 'Orka is waiting'),
    'paused': ('PAUSED', 'idle', True, 'Orka is paused'),
    'needs-you': ('NEEDS YOU', 'need', True, 'Orka needs you'),
    'failed': ('FAILED', 'fail', False, 'Orka failed'),
}

CSS = (
    '.sea{animation:drift 18s ease-in-out infinite alternate}.f{animation:rise 8s ease-in-out infinite}'
    '.f2{animation-duration:10.5s;animation-delay:-3s}.f3{animation-duration:12.5s;animation-delay:-7s}'
    '.dot{animation:live 1.8s ease-in-out infinite}.bar{animation:bar 2.6s linear infinite}'
    '@keyframes drift{from{transform:translateX(-3px)}to{transform:translateX(3px)}}'
    '@keyframes rise{0%,100%{transform:translateY(0)}50%{transform:translateY(3px)}}'
    '@keyframes live{0%,100%{opacity:1}50%{opacity:.35}}@keyframes bar{from{transform:translateX(-180px)}to{transform:translateX(864px)}}'
    '@media (prefers-reduced-motion:reduce){*{animation:none!important}}'
)

TXT = 'font:500 12.5px ui-monospace,SFMono-Regular,SF Mono,Menlo,Consolas,monospace;letter-spacing:.08em'

BADGES = {
    'working': ('Working', 'blue'), 'in-review': ('In review', 'blue'),
    'done': ('Done', 'green'), 'passed': ('Passed', 'green'), 'fixed': ('Fixed', 'green'),
    'changes-requested': ('Changes requested', 'amber'), 'needs-you': ('Needs you', 'amber'), 'p2': ('P2', 'amber'),
    'failed': ('Failed', 'red'), 'security-sensitive': ('Security-sensitive', 'red'), 'p0': ('P0', 'red'), 'p1': ('P1', 'red'),
    'next': ('Next', 'grey'), 'queued': ('Queued', 'grey'), 'paused': ('Paused', 'grey'), 'p3': ('P3', 'grey'), 'no-change': ('No change', 'grey'),
}

COLOURS = {'blue': '#0369a1', 'green': '#15803d', 'amber': '#b45309', 'red': '#b91c1c', 'grey': '#5b5c63'}


def uri(name):
    with open(os.path.join(ART, name + '.webp'), 'rb') as f:
        return 'data:image/webp;base64,' + base64.b64encode(f.read()).decode()


def panel(state, theme):
    word, tone, fins, alt = STATES[state]
    t = THEMES[theme]
    live = state == 'live'
    o = ['<svg xmlns="http://www.w3.org/2000/svg" width="864" height="230" viewBox="0 0 864 230" role="img" aria-label="%s"><title>%s</title>' % (alt, alt)]
    o.append('<style>text{%s}%s</style>' % (TXT, CSS if live else ''))
    o.append('<defs><clipPath id="c"><rect width="864" height="230" rx="11"/></clipPath><mask id="s" maskUnits="userSpaceOnUse" x="0" y="0" width="864" height="230"><image width="864" height="230" href="%s"/></mask>' % uri('m-sea' if fins else 'm-empty'))
    if fins:
        o.append('<mask id="f" maskUnits="userSpaceOnUse" x="0" y="0" width="180" height="74"><image width="180" height="74" href="%s"/></mask>' % uri('m-fin'))
    o.append('<linearGradient id="g" x1="0" y1="0" x2="0" y2="1"><stop offset="0" stop-color="%s" stop-opacity="0"/><stop offset="1" stop-color="%s"/></linearGradient>' % (t['bg'], t['bg']))
    o.append('<clipPath id="mi"><circle cx="32" cy="32" r="26.5"/></clipPath><mask id="mc" maskUnits="userSpaceOnUse" x="0" y="0" width="64" height="64"><rect width="64" height="64" fill="#fff"/><path d="%s" fill="#000"/></mask></defs>' % CUT)
    o.append('<g clip-path="url(#c)"><rect width="864" height="230" fill="%s"/><g class="sea"><rect width="864" height="230" fill="%s" mask="url(#s)"/></g>' % (t['bg'], t['ink']))
    if fins:
        for cls, x, y, scale in (('f f3', 233, 57, 0.5), ('f f2', 568, 49, 0.68), ('f', 345, 32, 1)):
            o.append('<g class="%s"><g transform="translate(%d %d) scale(%s)"><rect width="180" height="74" fill="%s" mask="url(#f)"/></g></g>' % (cls, x, y, scale, t['ink']))
    o.append('<rect y="147" width="864" height="83" fill="url(#g)"/>')
    o.append('<svg x="16" y="12" width="20" height="20" viewBox="0 0 64 64"><circle cx="32" cy="32" r="28" fill="none" stroke="%s" stroke-width="4"/><g clip-path="url(#mi)" mask="url(#mc)"><path d="%s" fill="%s"/><path d="%s" fill="%s"/></g></svg>' % (t['ink'], FIN, t['ink'], WAVES, t['sub']))
    o.append('<text x="45" y="26.5" fill="%s">ORKA</text>' % t['ink'])
    o.append('<circle class="dot" cx="%.1f" cy="22" r="3.5" fill="%s"/><text x="848" y="26.5" text-anchor="end" fill="%s">%s</text>' % (848 - len(word) * 8.6 - 9, t[tone], t[tone], word))
    o.append('<rect y="228" width="864" height="2" fill="%s"/>' % t['line'])
    if live:
        o.append('<rect class="bar" y="228" width="180" height="2" fill="%s"/>' % t['live'])
    o.append('</g><rect x="0.5" y="0.5" width="863" height="229" rx="11" fill="none" stroke="%s"/></svg>\n' % t['line'])
    return ''.join(o)


def badge(label, colour):
    text_length = round(len(label) * 6.3, 1)
    width = round(text_length + 18)
    return (
        '<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="20" viewBox="0 0 %d 20" role="img" aria-label="%s"><title>%s</title><rect width="%d" height="20" rx="10" fill="%s"/>'
        '<text x="%s" y="14" text-anchor="middle" textLength="%s" lengthAdjust="spacingAndGlyphs" fill="#fff" style="font:600 11px -apple-system,BlinkMacSystemFont,Segoe UI,Helvetica,Arial,sans-serif">%s</text></svg>\n'
        % (width, width, label, label, width, COLOURS[colour], width / 2, text_length, label)
    )


def write(name, content):
    with open(os.path.join(OUT, name), 'w', encoding='utf-8', newline='\n') as f:
        f.write(content)


os.makedirs(OUT, exist_ok=True)
for state in STATES:
    for theme in THEMES:
        write('panel-%s-%s.svg' % (state, theme), panel(state, theme))
for name, (label, colour) in BADGES.items():
    write('badge-%s.svg' % name, badge(label, colour))
