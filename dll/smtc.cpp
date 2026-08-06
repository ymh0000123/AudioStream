#include "smtc.h"
#include <atomic>
#include <chrono>
#include <cstring>
#include <mutex>
#include <string>
#include <windows.h>
#include <winrt/Windows.Foundation.h>
#include <winrt/Windows.Foundation.Collections.h>
#include <winrt/Windows.Media.Control.h>
#include <winrt/impl/Windows.Foundation.Collections.0.h>

#pragma comment(lib, "windowsapp")

using namespace winrt;
using namespace Windows::Foundation;
using namespace Windows::Foundation::Collections;
using namespace Windows::Media::Control;

using SMTCMgr = GlobalSystemMediaTransportControlsSessionManager;
using SMTCSession = GlobalSystemMediaTransportControlsSession;
using SMTCStatus = GlobalSystemMediaTransportControlsSessionPlaybackStatus;

static std::atomic<bool> g_ok{false};
static SMTCMgr g_mgr{nullptr};
static std::mutex g_mu;
static HANDLE g_hReady = NULL;
// 记录当前线程是否已由本 DLL 初始化过 WinRT apartment。
// Go 侧已将 worker goroutine 固定在单一 OS 线程并 CoInitializeEx(MTA)，
// 此处 thread_local 保证无论调用方线程身份如何，首次触碰 WinRT 前一定完成初始化，
// 防止从未初始化 apartment 的线程直接调用 WinRT 触发访问冲突。
static thread_local bool t_comInit = false;

static bool EnsureComInit() {
    if (t_comInit) return true;
    try {
        winrt::init_apartment(winrt::apartment_type::multi_threaded);
        t_comInit = true;
    } catch (...) { return false; }
    return true;
}
static char g_outBuf[4096];
static int32_t g_outLen = 0;

// ---- 会话/元数据缓存：把系统级 SMTC 交互降到最低 ----
//
// 背景：explorer.exe 承载系统 SMTC（媒体控件 UI）基础设施。每轮查询若都
// 重新枚举会话（GetSessions）并异步拉取元数据（TryGetMediaPropertiesAsync），
// 会持续给 shell 与媒体应用制造跨进程往返，轮询频率高时 explorer 会卡死。
//
// 策略（全部在 g_mu 保护下访问）：
//   1. 会话枚举 GetSessions 每 5s 一次，其余轮询复用缓存的活动会话；
//   2. 元数据（标题/艺术家/专辑）异步拉取仅每 15s 一次，或会话切换/换曲时；
//   3. 每轮只做同步的 GetPlaybackInfo + GetTimelineProperties（轻量本地读）。
static SMTCSession g_act{nullptr};
static std::string g_title, g_artist, g_album;
static int64_t g_pos = 0;
static std::chrono::steady_clock::time_point g_lastEnum{};
static std::chrono::steady_clock::time_point g_lastProp{};

static int EscJson(const std::string& s, char* d, int ds) {
    int p = 0;
    for (char c : s) {
        if (c=='"'||c=='\\') { if(p<ds-2){d[p++]='\\';d[p++]=c;} }
        else if (c=='\n') { if(p<ds-2){d[p++]='\\';d[p++]='n';} }
        else if (c=='\r') { if(p<ds-2){d[p++]='\\';d[p++]='r';} }
        else if (c=='\t') { if(p<ds-2){d[p++]='\\';d[p++]='t';} }
        else if ((unsigned char)c<0x20) { p+=snprintf(d+p,ds-p,"\\u%04x",(unsigned char)c); }
        else { if(p<ds-1) d[p++]=c; }
    }
    if(p<ds) d[p]=0;
    return p;
}

static void DoQuery() {
    if (!g_mgr) { g_outBuf[0]=0; g_outLen=0; return; }
    auto now = std::chrono::steady_clock::now();

    // 会话枚举是系统级重操作（shell 聚合所有媒体会话），只每 5s 一次。
    if (!g_act || now - g_lastEnum > std::chrono::seconds(5)) {
        g_lastEnum = now;
        SMTCSession act{nullptr}, first{nullptr};
        try {
            auto ss = g_mgr.GetSessions();
            for (auto const& s : ss) {
                if (!first) first = s;
                try { if (s.GetPlaybackInfo().PlaybackStatus()==SMTCStatus::Playing){act=s;break;} } catch(...){}
            }
        } catch(...) { act = nullptr; }
        if (!act && first) act = first;
        if (g_act != act) {
            g_act = act;
            g_lastProp = {}; // 会话变化 → 下一轮立即刷新元数据
        }
    }
    if (!g_act) { g_outBuf[0]=0; g_outLen=0; return; }

    // 轻量同步读：播放状态 + 时间轴。会话失效则丢弃缓存，下轮重新枚举。
    bool playing=false; int64_t pos=0,dur=0;
    try {
        playing = (g_act.GetPlaybackInfo().PlaybackStatus() == SMTCStatus::Playing);
        auto tl = g_act.GetTimelineProperties();
        pos = tl.Position().count()/10000; dur = tl.EndTime().count()/10000;
    } catch(...) {
        g_act = nullptr;
        g_outBuf[0]=0; g_outLen=0;
        return;
    }

    // 元数据异步拉取按需触发：超过 15s 未刷新，或位置回跳（换曲）。
    // 不用裸 .get()：WinRT async 在没有媒体源或系统 SMTC 忙碌时可能永不完成，
    // 会永久卡住 worker 线程（进而拖住 go test 乃至进程退出）。改为轮询
    // Status() 限时 3s，未完成就保留旧元数据，绝不阻塞。
    if (now - g_lastProp > std::chrono::seconds(15) || g_pos > pos + 500) {
        g_lastProp = now;
        std::string t,a,al;
        try {
            auto op = g_act.TryGetMediaPropertiesAsync();
            AsyncStatus st = op.Status();
            for (int i = 0; i < 30 && st == AsyncStatus::Started; i++) {
                Sleep(100);
                st = op.Status();
            }
            if (st == AsyncStatus::Completed) {
                auto mp = op.GetResults();
                t = winrt::to_string(mp.Title()); a = winrt::to_string(mp.Artist()); al = winrt::to_string(mp.AlbumTitle());
            }
        } catch(...) {}
        g_title=t; g_artist=a; g_album=al;
    }
    g_pos = pos;

    char et[512],ea[512],eb[512];
    EscJson(g_title,et,sizeof(et)); EscJson(g_artist,ea,sizeof(ea)); EscJson(g_album,eb,sizeof(eb));
    g_outLen = snprintf(g_outBuf, sizeof(g_outBuf),
        "{\"has_session\":true,\"playing\":%s,\"title\":\"%s\","
        "\"artist\":\"%s\",\"album\":\"%s\",\"position\":%lld,\"duration\":%lld}",
        playing?"true":"false",et,ea,eb,(long long)pos,(long long)dur);
}

// Init thread: MTA init, then use resume_background to get manager on threadpool
static DWORD WINAPI InitThread(LPVOID) {
    try {
        winrt::init_apartment(winrt::apartment_type::multi_threaded);
    } catch (...) { SetEvent(g_hReady); return 1; }

    try {
        // RequestAsync then get() on threadpool via resume_background
        auto op = SMTCMgr::RequestAsync();
        // The .get() call on MTA should work if we're on a threadpool thread
        // But we need to block this thread. Use a blocking wait with timeout.
        // Actually, on MTA, the completion fires on a threadpool thread.
        // .get() should unblock when that happens.
        // The issue was that .get() deadlocked — let's try a different approach:
        // poll Status() with Sleep in a loop
        for (int i = 0; i < 500; i++) { // 5 seconds max
            if (op.Status() != AsyncStatus::Started) break;
            Sleep(10);
        }
        if (op.Status() == AsyncStatus::Completed) {
            g_mgr = op.GetResults();
        }
    } catch (...) { g_mgr = nullptr; }

    g_ok = (g_mgr != nullptr);
    SetEvent(g_hReady);
    return 0;
}

extern "C" {

int32_t SMTC_API SmtcInit(void) {
    if (g_ok) return 0;
    if (!EnsureComInit()) return 1;
	g_hReady = CreateEventW(NULL, TRUE, FALSE, NULL);
	HANDLE hThread = CreateThread(NULL, 0, InitThread, NULL, 0, NULL);
	if (!hThread) return 1;
    WaitForSingleObject(g_hReady, 10000);
    CloseHandle(hThread);
    return g_ok ? 0 : 1;
}

int32_t SMTC_API SmtcQuery(char* buf, int32_t bs) {
    if (!g_ok || !buf || bs <= 0) return -1;
    if (!EnsureComInit()) return -1;
    std::lock_guard lk(g_mu);
    DoQuery();
    if (g_outLen <= 0) { buf[0]=0; return 0; }
    int32_t n = g_outLen;
    if (n >= bs) n = bs - 1;
    memcpy(buf, g_outBuf, n);
    buf[n] = '\0';
    return n;
}

void SMTC_API SmtcClose(void) {
    g_ok = false;
    g_mgr = nullptr;
    if (t_comInit) {
        t_comInit = false;
        try { winrt::uninit_apartment(); } catch (...) {}
    }
}

}
