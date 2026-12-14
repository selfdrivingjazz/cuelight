package com.selfdrivingjazz.cuelight.node

import java.net.URI
import java.security.SecureRandom

/** A capability held only by the trusted top-level node document, never its web zones. */
class NodeBridgeGrant {
    private val key: String
    @Volatile private var active = false

    init {
        val bytes = ByteArray(32)
        SecureRandom().nextBytes(bytes)
        val digits = "0123456789abcdef"
        val chars = CharArray(bytes.size * 2)
        for (i in bytes.indices) {
            val value = bytes[i].toInt() and 255
            chars[i * 2] = digits[value ushr 4]
            chars[i * 2 + 1] = digits[value and 15]
        }
        key = String(chars)
    }

    /** Fragments are not sent in HTTP requests or referrers. Keep the key across page reloads. */
    fun pageUrl(nodeUrl: String): String {
        val fragment = nodeUrl.substringAfter('#', "").split('&').filter { it.isNotEmpty() && !it.startsWith("cuelight-android-key=") }
        return nodeUrl.substringBefore('#') + "#" + (fragment + "cuelight-android-key=$key").joinToString("&")
    }

    fun isNodePage(url: String, nodeUrl: String): Boolean {
        val actual = try { URI(url).normalize() } catch (_: Exception) { return false }
        val expected = try { URI(nodeUrl).normalize() } catch (_: Exception) { return false }
        fun port(uri: URI): Int = if (uri.port != -1) uri.port else if (uri.scheme.equals("https", true)) 443 else 80
        return actual.userInfo == null && actual.scheme.equals(expected.scheme, true) &&
            actual.host != null && actual.host.equals(expected.host, true) && port(actual) == port(expected) &&
            actual.rawPath.orEmpty().trimEnd('/') == expected.rawPath.orEmpty().trimEnd('/') &&
            actual.rawQuery == expected.rawQuery
    }

    /** WebViewClient invokes this only for main-document navigation, not iframe loads. */
    fun activate(url: String, nodeUrl: String) {
        active = isNodePage(url, nodeUrl) && url.substringAfter('#', "").split('&').any { it == "cuelight-android-key=$key" }
    }

    fun deactivate() { active = false }

    fun accepts(candidate: String): Boolean {
        if (!active || candidate.length != key.length) return false
        var different = 0
        for (i in key.indices) different = different or (candidate[i].code xor key[i].code)
        return different == 0
    }
}
