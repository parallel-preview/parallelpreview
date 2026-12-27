import { create } from 'zustand';
import type { Session, SessionUser } from '../api/types';
import { bridge } from '../lib/platform';

// A view of the host app's authenticated member, never a second persisted login.
export const useAuthStore = create<{
 session: Session | null;
 setSession: (session: Session) => void;
 clear: () => void;
}>((set) => ({
 session:null,
 setSession: (session) => { set({session}); bridge()?.setSession(session.token); },
 // Clears only this sign-in state; signing out of the whole app (billing got a 401) is the caller's job via lib/shellAccount's logout: the takeover screens (public page, MCP takeover page)
 // import this too and must not pull in the SDK and the app shell
 clear: () => { set({session:null}); bridge()?.setSession(null); },
}));
export function updateMemberSession(user?: Partial<SessionUser>) {
 const token = localStorage.getItem('accessToken');
 if (!token) { useAuthStore.getState().clear(); return; }
 const previous = useAuthStore.getState().session;
 useAuthStore.getState().setSession({token,expiresAt:'',user:{
  login:'',name:'',avatarUrl:'',tenantId:'',emailMasked:'',...previous?.user,...user,
 }});
}
