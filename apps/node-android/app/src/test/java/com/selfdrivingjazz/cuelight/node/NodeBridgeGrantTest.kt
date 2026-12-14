package com.selfdrivingjazz.cuelight.node

import java.net.URI
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class NodeBridgeGrantTest {
    private val node = "https://control.example.test:8454/node/"
    private fun key(url: String): String = URI(url).rawFragment.split('&').first { it.startsWith("cuelight-android-key=") }.substringAfter('=')

    @Test fun onlyTheConfiguredMainDocumentWithItsCapabilityCanUseTheBridge() {
        val grant = NodeBridgeGrant()
        val page = grant.pageUrl(node)
        val key = key(page)
        assertFalse(grant.accepts(key))
        grant.activate(page, node)
        assertTrue(grant.accepts(key))
        assertFalse(grant.accepts(""))
        assertFalse(grant.accepts(key.dropLast(1) + if (key.last() == 'a') 'b' else 'a'))
        grant.activate(node, node)
        assertFalse(grant.accepts(key))
    }

    @Test fun theSameKeyCannotAuthorizeAnotherOriginPortPathOrAnInactiveDocument() {
        val grant = NodeBridgeGrant()
        val page = grant.pageUrl(node)
        val key = key(page)
        for (foreign in listOf("https://panel.example.test/node/", "http://control.example.test:8454/node/", "https://control.example.test:8455/node/", "https://control.example.test:8454/node/child", "https://control.example.test:8454/admin", "https://user@control.example.test:8454/node/")) {
            grant.activate(grant.pageUrl(foreign), node)
            assertFalse(grant.accepts(key))
        }
        grant.activate(page, node)
        assertTrue(grant.accepts(key))
        grant.deactivate()
        assertFalse(grant.accepts(key))
    }

    @Test fun capabilityIsAFragmentAndRootMatchingDoesNotBroadenTheNodePath() {
        val grant = NodeBridgeGrant()
        val page = grant.pageUrl("$node?mode=tv#existing=value")
        assertEquals("mode=tv", URI(page).rawQuery)
        assertTrue(URI(page).rawFragment.startsWith("existing=value&cuelight-android-key="))
        assertTrue(grant.isNodePage("https://CONTROL.example.test:8454/node#x", node))
        assertFalse(grant.isNodePage("${node}untrusted", node))
        assertFalse(grant.isNodePage("$node?other=1", node))
    }
}
