#!/bin/sh
# 一键构建 Android 客户端（macOS / Linux 都可用；Windows 用 build-android.ps1）。
#
# 用法（在仓库根目录）：
#   ./scripts/build-android.sh              # 拉代码 + 建 AAR + 建 APK + 装到手机
#   ./scripts/build-android.sh --no-pull    # 不拉代码（改的是本地未提交代码）
#   ./scripts/build-android.sh --no-aar     # 跳过 AAR（只改了 Kotlin 时快很多）
#   ./scripts/build-android.sh --no-install # 只构建，不安装（CI 用这个）
#
# GitHub Actions 的 android workflow 也调这个脚本（--no-pull --no-install），
# 所以这里的步骤就是"官方构建流程"，别在 yml 里另写一套。
#
# 依赖（首次配置见 docs/android-dev-mac.md）：
#   JDK 17        —— JAVA_HOME，或 macOS 上记在 ~/.jdk-path
#   Go 1.27+      —— ~/go-sdk/go/bin/go 或 PATH 里的 go
#   gomobile      —— ~/go/bin/gomobile 或 PATH 里
#   Android SDK   —— ANDROID_HOME（默认 ~/android-sdk），需 platform-tools/platforms/build-tools
#   Android NDK   —— ANDROID_HOME/ndk/<version>
#
# 踩过的坑（都在这里处理了）：
#   1. git checkout/pull 会把 android/gradlew 的执行位还原掉 → 每次 chmod +x
#   2. gomobile 会先清空 -o 指定的文件，直接写目标文件时中途失败会留下 0 字节
#      AAR（APK 里没有 libgojni.so，装上去直接崩）→ 先写临时文件再替换
#   3. gomobile 收尾要调 javac，JDK 必须在 PATH 上
#   4. 临时文件必须以 .aar 结尾（gomobile 校验扩展名）
#   5. Go 默认按 4 KB 页对齐 ELF 的 PT_LOAD 段，Android 15+ 的 16 KB 页设备
#      会拒绝加载并弹"不符合 16 KB 对齐要求"→ bind 时传
#      -ldflags=-extldflags=-Wl,-z,max-page-size=16384

set -e

PULL=1
BUILD_AAR=1
INSTALL=1
for arg in "$@"; do
    case "$arg" in
    --no-pull) PULL=0 ;;
    --no-aar) BUILD_AAR=0 ;;
    --no-install) INSTALL=0 ;;
    -h | --help)
        # 打印从第 2 行到第一个非注释行之间的内容。
        # 不用硬编码行号：注释块长度会变，写死就会截断。
        sed -n '2,/^[^#]/p' "$0" | sed '$d' | sed 's/^# \{0,1\}//'
        exit 0
        ;;
    *)
        echo "未知参数：$arg（用 --help 查看用法）" >&2
        exit 2
        ;;
    esac
done

ROOT=$(cd "$(dirname "$0")/.." && pwd)
cd "$ROOT"

# ---- 环境 ----

if [ -z "$JAVA_HOME" ]; then
    if [ -f "$HOME/.jdk-path" ]; then
        JAVA_HOME=$(cat "$HOME/.jdk-path")
    elif [ -d "/Library/Java/JavaVirtualMachines" ]; then
        JAVA_HOME=$(/usr/libexec/java_home -v 17 2>/dev/null || true)
    fi
fi
[ -n "$JAVA_HOME" ] && [ -x "$JAVA_HOME/bin/javac" ] || {
    echo "找不到 JDK 17：设置 JAVA_HOME，或把路径写进 ~/.jdk-path" >&2
    exit 1
}

# Go：优先用单独装的 SDK（mini 上系统 go 太旧）
if [ -x "$HOME/go-sdk/go/bin/go" ]; then
    GO="$HOME/go-sdk/go/bin/go"
    PATH="$HOME/go-sdk/go/bin:$PATH"
elif command -v go >/dev/null 2>&1; then
    GO=go
else
    echo "找不到 go" >&2
    exit 1
fi
# Go 版本策略。这里有个坑值得记下来：
#
# GOTOOLCHAIN=auto 让 go 按 go.mod 的 go 指令自动获取足够新的工具链，
# 本机 go 太旧时能自愈。但 **gomobile 内部会再调一次 `go mod tidy`**，
# 那次调用拿到的工具链未必和外面一致 —— 实测出现过"外面 1.27.3、
# 里面 1.27.0"的情况，于是 bind 报：
#     module requires go >= 1.27.1 (running go 1.27.0)
#
# 处理办法：
#  1. 先用 auto 让 go 把足够新的工具链解析/下载好，问出它最终用的 GOROOT。
#  2. 把那个 GOROOT 显式导出，并把 GOTOOLCHAIN 锁成 local。
#     这样 gomobile 内部的 `go mod tidy` 也只会用这一个 —— 它没法再挑。
export GOTOOLCHAIN=auto
GO_GOROOT=$("$GO" env GOROOT)
if [ -n "$GO_GOROOT" ] && [ -x "$GO_GOROOT/bin/go" ]; then
    export GOROOT="$GO_GOROOT"
    GO="$GO_GOROOT/bin/go"
    PATH="$GO_GOROOT/bin:$PATH"
    export PATH
fi
export GOTOOLCHAIN=local
echo "Go：$("$GO" version)（GOROOT=$GO_GOROOT）"

# gomobile：优先 $GOPATH/bin（CI 里 GOPATH 可能不是 ~/go），再试 PATH。
GOMOBILE="$(go env GOPATH)/bin/gomobile"
[ -x "$GOMOBILE" ] || GOMOBILE="$HOME/go/bin/gomobile"
[ -x "$GOMOBILE" ] || GOMOBILE=$(command -v gomobile || true)
[ -n "$GOMOBILE" ] || {
    echo "找不到 gomobile：$GO install golang.org/x/mobile/cmd/gomobile" >&2
    exit 1
}

export JAVA_HOME
# 把 gomobile 所在目录也放进 PATH（bind 收尾要调 javac 与 gomobile 自身）
PATH="$JAVA_HOME/bin:$(go env GOPATH)/bin:$HOME/go/bin:$PATH"

# Android SDK：ANDROID_HOME 优先，退回 ANDROID_SDK_ROOT（CI 里常见后者），
# 最后才用本机默认路径。
if [ -z "$ANDROID_HOME" ]; then
    ANDROID_HOME="${ANDROID_SDK_ROOT:-$HOME/android-sdk}"
fi
[ -d "$ANDROID_HOME" ] || {
    echo "找不到 Android SDK：$ANDROID_HOME" >&2
    exit 1
}
export ANDROID_HOME
export ANDROID_SDK_ROOT="$ANDROID_HOME"

if [ -z "$ANDROID_NDK_HOME" ]; then
    ANDROID_NDK_HOME=$(ls -d "$ANDROID_HOME"/ndk/* 2>/dev/null | sort -V | tail -1)
fi
[ -n "$ANDROID_NDK_HOME" ] && [ -d "$ANDROID_NDK_HOME" ] || {
    echo "找不到 NDK：$ANDROID_HOME/ndk（用 sdkmanager 安装）" >&2
    exit 1
}
export ANDROID_NDK_HOME

ADB="$ANDROID_HOME/platform-tools/adb"

step() { printf '\n\033[36m== %s ==\033[0m\n' "$1"; }

# ---- 1. 拉代码 ----
if [ "$PULL" = 1 ]; then
    step "拉取最新代码"
    git pull --ff-only
fi

# gradlew 的执行位常被 git 还原掉，每次都要补
chmod +x android/gradlew

# ---- 2. 构建 AAR（Go 内核）----
if [ "$BUILD_AAR" = 1 ]; then
    step "构建 AAR（gomobile bind）"
    mkdir -p android/app/libs
    TMP_AAR=android/app/libs/bridge-build.aar
    rm -f "$TMP_AAR"
    # 必须先写临时文件：见文件头注释的坑 2
    # -ldflags 里两项：
    #   -s -w：去掉符号表与 DWARF。加了 tailcat（tailscale+gvisor）之后
    #     一个 ABI 的 .so 就有几十 MB，带上符号 AAR 是 64 MB、APK 是 198 MB；
    #     -s -w 能把它砍掉四成多。代价是崩溃栈里只有地址、没有函数名。
    #   -extldflags=max-page-size=16384：Go 默认按 4 KB 页对齐 PT_LOAD 段，
    #     Android 15+ 的 16 KB 页设备会拒绝加载（开机弹"此应用不符合 16 KB 对齐要求"）。
    #     只改了对齐，不影响功能。
    if ! CGO_ENABLED=0 "$GOMOBILE" bind \
        -target=android/arm64,android/arm,android/amd64,android/386 \
        -androidapi=24 \
        -ldflags="-s -w -extldflags=-Wl,-z,max-page-size=16384" \
        -o "$TMP_AAR" ./mobile/bridge; then
        rm -f "$TMP_AAR"
        echo "gomobile bind 失败" >&2
        exit 1
    fi
    if [ ! -s "$TMP_AAR" ]; then
        echo "gomobile bind 没有产出有效 AAR" >&2
        exit 1
    fi
    mv -f "$TMP_AAR" android/app/libs/bridge.aar
    echo "AAR 完成"
else
    step "跳过 AAR（--no-aar）"
    [ -f android/app/libs/bridge.aar ] || {
        echo "android/app/libs/bridge.aar 不存在，不能跳过 AAR" >&2
        exit 1
    }
fi

# ---- 3. 构建 APK ----
step "构建 APK"
(
    cd android
    ./gradlew :app:assembleDebug --console=plain
)
APK="android/app/build/outputs/apk/debug/app-debug.apk"
[ -f "$APK" ] || {
    echo "APK 没有生成：$APK" >&2
    exit 1
}
# Gradle 的 outputs 目录偶尔会被后续任务清掉，先复制一份到稳定位置再装
STABLE_APK=build/app-debug.apk
mkdir -p build
cp -f "$APK" "$STABLE_APK"
echo "APK：$STABLE_APK（$(du -h "$STABLE_APK" | cut -f1)）"

# ---- 4. 16 KB 页大小自检 ----
# Android 15+ 的 16 KB 页设备会拒绝加载未按 16 KB 对齐的 .so（表现为安装后
# 弹"此应用不符合 16 KB 对齐要求"）。这里在装之前把关，避免装上一个
# 手机上直接跑不起来、或每次启动都弹警告的包。
step "检查 16 KB 页大小对齐"
if command -v python3 >/dev/null 2>&1; then
    if ! python3 "$ROOT/scripts/check-16kb.py" "$APK"; then
        echo "" >&2
        echo "有 .so 未按 16 KB 对齐。若是 libgojni.so，检查 gomobile bind 是否" >&2
        echo "带上了 -ldflags=-extldflags=-Wl,-z,max-page-size=16384。" >&2
        exit 1
    fi
else
    echo "跳过（没有 python3）" >&2
fi

# ---- 5. 安装 ----
if [ "$INSTALL" = 1 ]; then
    step "安装到设备"
    if ! "$ADB" devices | tail -n +2 | grep -q "device$"; then
        echo "没有连接的设备（adb devices 为空），跳过安装" >&2
        exit 1
    fi
    # -r 覆盖安装并保留数据。签名不同才会失败——那时需要先 uninstall，
    # 但那会清空 App 里保存的连接参数，所以不自动做。
    if ! "$ADB" install -r "$STABLE_APK"; then
        echo "" >&2
        echo "安装失败。若提示签名不一致（INSTALL_FAILED_UPDATE_INCOMPATIBLE），" >&2
        echo "需要用同一份 debug keystore 构建，或手动 adb uninstall（会清空 App 数据）" >&2
        exit 1
    fi
    echo "已安装"
fi

step "完成"
