//go:build windows

package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// Su Windows la cartella aperta può stare ovunque (SetWorkDir accetta qualunque percorso
// assoluto), non solo nel profilo dell'utente: fuori dal profilo erediterebbe le
// autorizzazioni della cartella padre, spesso leggibili da tutti gli utenti del PC.

// ownedByMe dice se la cartella appartiene all'utente che esegue il programma. Il
// proprietario può essere anche il gruppo Administrators: Windows lo assegna alle cartelle
// create da un amministratore, e un utente standard non può impostarlo.
func ownedByMe(path string, fi os.FileInfo) bool {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return false
	}
	me, err := currentUserSID()
	if err != nil {
		return false
	}
	if owner.Equals(me) {
		return true
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	return err == nil && owner.Equals(admins)
}

// restrictDir toglie ogni accesso agli altri utenti, come 0700 su Linux e macOS: la
// cartella non eredita più le autorizzazioni della cartella padre, e solo l'utente, SYSTEM e
// gli amministratori (gli stessi del profilo utente) hanno accesso a lei e al suo contenuto.
func restrictDir(dir string) error {
	acl, err := workDirACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, acl, nil)
}

// workDirSIDs sono gli account che possono accedere alla cartella aperta.
func workDirSIDs() ([]*windows.SID, error) {
	me, err := currentUserSID()
	if err != nil {
		return nil, err
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return nil, err
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return nil, err
	}
	return []*windows.SID{me, system, admins}, nil
}

// fileAllAccess è "Controllo completo" su file e cartelle (FILE_ALL_ACCESS, che x/sys non
// definisce). Si usa al posto di GENERIC_ALL: un diritto generico scritto in una ACL esistente
// non viene sempre tradotto da Windows nei diritti specifici.
const fileAllAccess = windows.STANDARD_RIGHTS_ALL | 0x1FF

func workDirACL() (*windows.ACL, error) {
	sids, err := workDirSIDs()
	if err != nil {
		return nil, err
	}
	entries := make([]windows.EXPLICIT_ACCESS, 0, len(sids))
	for _, sid := range sids {
		entries = append(entries, windows.EXPLICIT_ACCESS{
			AccessPermissions: fileAllAccess,
			AccessMode:        windows.GRANT_ACCESS,
			Inheritance:       windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
				TrusteeValue: windows.TrusteeValueFromSID(sid),
			},
		})
	}
	return windows.ACLFromEntries(entries, nil)
}

func currentUserSID() (*windows.SID, error) {
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	// copia: tu.User.Sid punta dentro il buffer di tu
	return tu.User.Sid.Copy()
}
