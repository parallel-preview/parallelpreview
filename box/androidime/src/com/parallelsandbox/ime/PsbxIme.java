// PSBX Input: types Chinese (anything `adb shell input text` cannot type) into the Android emulator during takeover.
//
// Why an input method: `input text` only knows ASCII that maps to keys. Going through the clipboard and a paste
// key does not work either: web inputs in Chrome/WebView only read the clipboard within 5 seconds of a tap on
// the screen, so slow typing drops characters. An input method's commitText is the standard channel every app
// accepts (native, web, WebView, Compose, Flutter); Appium's unicodeKeyboard and ADBKeyBoard work the same way.
//
// boxd switches to this IME with `ime set` only when it has non-ASCII text to type, and switches back to the
// original keyboard after a few idle seconds. Commands arrive as broadcasts (the sender needs INJECT_EVENTS,
// which only shell/system have, so ordinary apps cannot send them):
//   am broadcast -a com.parallelsandbox.ime.COMMIT --es b64 <base64 of the UTF-8 text>
//   am broadcast -a com.parallelsandbox.ime.COMMIT --es key KEYCODE_DEL
// Result codes: 1 committed to the input field, 2 the IME is not attached to an input field yet (boxd retries),
// 3 bad arguments. This IME has no view: the on-screen keyboard hides when it is switched in and comes back after.
package com.parallelsandbox.ime;

import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;
import android.content.IntentFilter;
import android.inputmethodservice.InputMethodService;
import android.os.Build;
import android.util.Base64;
import android.view.KeyEvent;
import android.view.inputmethod.InputConnection;

public final class PsbxIme extends InputMethodService {
    static final String ACTION = "com.parallelsandbox.ime.COMMIT";
    static final String SENDER_PERMISSION = "android.permission.INJECT_EVENTS";

    private final BroadcastReceiver receiver = new BroadcastReceiver() {
        @Override
        public void onReceive(Context context, Intent intent) {
            setResultCode(handle(intent));
        }
    };

    @Override
    public void onCreate() {
        super.onCreate();
        IntentFilter filter = new IntentFilter(ACTION);
        if (Build.VERSION.SDK_INT >= 33) {
            registerReceiver(receiver, filter, SENDER_PERMISSION, null, Context.RECEIVER_EXPORTED);
        } else {
            registerReceiver(receiver, filter, SENDER_PERMISSION, null);
        }
    }

    @Override
    public void onDestroy() {
        unregisterReceiver(receiver);
        super.onDestroy();
    }

    int handle(Intent intent) {
        String b64 = intent.getStringExtra("b64");
        String key = intent.getStringExtra("key");
        InputConnection ic = getCurrentInputConnection();
        if (ic == null || !getCurrentInputStarted()) return 2;
        if (b64 != null) {
            String text;
            try {
                text = new String(Base64.decode(b64, Base64.DEFAULT), "UTF-8");
            } catch (Exception e) {
                return 3;
            }
            return ic.commitText(text, 1) ? 1 : 2;
        }
        if (key != null) {
            int code = KeyEvent.keyCodeFromString(key);
            if (code == KeyEvent.KEYCODE_UNKNOWN) return 3;
            sendDownUpKeyEvents(code);
            return 1;
        }
        return 3;
    }

    // No on-screen keyboard: people type from their own phone, and the AI uses adb.
    @Override
    public boolean onEvaluateInputViewShown() {
        return false;
    }

    @Override
    public boolean onEvaluateFullscreenMode() {
        return false;
    }
}
