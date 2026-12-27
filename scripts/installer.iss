; The installer. Build it with release-installer.ps1.

#ifndef Arch
  #define Arch "amd64"
#endif
#ifndef AppVersion
  #define AppVersion "0.9.3"
#endif

[Setup]
; Never change AppId: Windows recognizes earlier versions by it.
AppId={{6B1E1B0E-6C0B-4E57-9B57-6E2C7A0F5D11}
AppName=ShadowVault
AppVersion={#AppVersion}
AppVerName=ShadowVault {#AppVersion}
AppPublisher=ShadowVault
VersionInfoVersion={#AppVersion}
; The service has full rights over the computer, so its programs must be where
; only administrators can change them. The folder is therefore not a choice.
DefaultDirName={autopf}\ShadowVault
DisableDirPage=yes
UsePreviousAppDir=no
DisableProgramGroupPage=yes
PrivilegesRequired=admin
#if Arch == "arm64"
ArchitecturesAllowed=arm64
ArchitecturesInstallIn64BitMode=arm64
#else
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
#endif
MinVersion=10.0.17763
OutputDir=..\dist
OutputBaseFilename=ShadowVault-Setup-{#AppVersion}-{#Arch}
SetupIconFile=..\gui\icons\app.ico
UninstallDisplayIcon={app}\ShadowVault-GUI.exe
WizardStyle=modern dynamic
Compression=lzma2
SolidCompression=yes
; PrepareToInstall and the uninstaller end the programs themselves: closing the
; app's window only hides it.
CloseApplications=no

[Files]
; First, because PrepareToInstall takes it out before anything is installed.
Source: "..\dist\{#Arch}\shadowvaultd.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "..\dist\{#Arch}\shadowvault.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "..\dist\{#Arch}\ShadowVault-GUI.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "..\LICENSE"; DestDir: "{app}"; DestName: "LICENSE.txt"; Flags: ignoreversion
Source: "..\dist\{#Arch}\THIRD-PARTY-LICENSES.txt"; DestDir: "{app}"; Flags: ignoreversion

[Icons]
Name: "{autoprograms}\ShadowVault"; Filename: "{app}\ShadowVault-GUI.exe"

[Run]
Filename: "{app}\ShadowVault-GUI.exe"; Description: "Open ShadowVault"; Flags: postinstall nowait skipifsilent runascurrentuser

[Messages]
FinishedLabel=ShadowVault is installed.%n%nIts service makes the scheduled backups, whether or not the app is open.

[Code]
const
  ServiceKey = 'SYSTEM\CurrentControlSet\Services\ShadowVault';
  WebViewClient = 'Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}';
  WebViewURL = 'https://go.microsoft.com/fwlink/p/?LinkId=2124703';
  TaskFolder = 'ShadowVault tray';
  ExitBusy = 4;

var
  DeleteSettings: Boolean;
  NewInstall: Boolean;

function Run(const Exe, Params: String; var Code: Integer): Boolean;
begin
  Result := Exec(Exe, Params, '', SW_HIDE, ewWaitUntilTerminated, Code);
  Log(Format('%s %s: exit code %d', [Exe, Params, Code]));
end;

function ServiceInstalled: Boolean;
begin
  Result := RegKeyExists(HKLM, ServiceKey);
end;

// Asks before a backup or restore is interrupted. Without a user, the answer is
// yes: backups start again by themselves.
function MayInterrupt(const Service, Question: String): Boolean;
var
  Code: Integer;
begin
  Result := True;
  if ServiceInstalled and Run(Service, 'busy', Code) and (Code = ExitBusy) then
    Result := SuppressibleMsgBox('A backup or restore is running.' + #13#10#13#10 + Question,
      mbConfirmation, MB_YESNO or MB_DEFBUTTON2, IDYES) = IDYES;
end;

procedure CloseApp;
var
  Code: Integer;
begin
  Run(ExpandConstant('{sys}\taskkill.exe'), '/f /im ShadowVault-GUI.exe', Code);
  // Windows lets go of the file slightly later.
  if Code = 0 then
    Sleep(1000);
end;

function PrepareToInstall(var NeedsRestart: Boolean): String;
var
  Service: String;
  Code: Integer;
begin
  Result := '';
  NewInstall := not FileExists(ExpandConstant('{app}\ShadowVault-GUI.exe'));
  ExtractTemporaryFile('shadowvaultd.exe');
  Service := ExpandConstant('{tmp}\shadowvaultd.exe');

  if not MayInterrupt(Service, 'Stop it and continue? A backup starts again by itself afterwards; a restore does not.') then
  begin
    Result := 'A backup or restore is running. Run Setup again when it has finished.';
    exit;
  end;

  if ServiceInstalled and (not Run(Service, 'stop', Code) or (Code <> 0)) then
  begin
    Result := 'The ShadowVault service could not be stopped. Restart the computer and run Setup again.';
    exit;
  end;

  CloseApp;
end;

function HasWebView: Boolean;
var
  Version: String;
begin
  Result := (RegQueryStringValue(HKLM32, 'SOFTWARE\' + WebViewClient, 'pv', Version) or
    RegQueryStringValue(HKCU, 'Software\' + WebViewClient, 'pv', Version)) and
    (Version <> '') and (Version <> '0.0.0.0');
end;

// The app's window needs WebView2, which Windows 11 has and Windows 10 may not.
procedure InstallWebView;
var
  Code: Integer;
  Done: Boolean;
begin
  if HasWebView then
    exit;

  WizardForm.StatusLabel.Caption := 'Downloading and installing Microsoft Edge WebView2...';
  Done := False;
  try
    DownloadTemporaryFile(WebViewURL, 'webview2.exe', '', nil);
    Done := Run(ExpandConstant('{tmp}\webview2.exe'), '/silent /install', Code) and HasWebView;
  except
    Log(GetExceptionMessage);
  end;

  if not Done then
    SuppressibleMsgBox('Microsoft Edge WebView2, which shows the ShadowVault window, could not be installed. ' +
      'Install it from Microsoft''s website before opening ShadowVault. Backups do not need it.', mbInformation, MB_OK, IDOK);
end;

procedure StartService;
var
  Service, Path: String;
  Code: Integer;
begin
  Service := ExpandConstant('{app}\shadowvaultd.exe');

  // One that was set up by hand may run from another folder.
  if RegQueryStringValue(HKLM, ServiceKey, 'ImagePath', Path) and (Pos(Lowercase(Service), Lowercase(Path)) = 0) then
    Run(Service, 'uninstall', Code);

  if ServiceInstalled then
    Path := 'start'
  else
    Path := 'install';

  if not Run(Service, Path, Code) or (Code <> 0) then
    SuppressibleMsgBox('The ShadowVault service could not be started, so nothing is backed up yet. ' +
      'Restart the computer, then open ShadowVault, which offers to start it.', mbError, MB_OK, IDOK);
end;

// Shows the tray icon at sign-in, for the user who installs. An update leaves this
// alone, because the user may have turned it off in the app.
procedure ShowTrayAtSignIn;
var
  Code: Integer;
begin
  if NewInstall and (not Run(ExpandConstant('{app}\ShadowVault-GUI.exe'), '-autostart', Code) or (Code <> 0)) then
    Log('The tray icon will not be shown at sign-in. It can be turned on in the app.');
end;

procedure CurStepChanged(CurStep: TSetupStep);
begin
  if CurStep = ssPostInstall then
  begin
    WizardForm.StatusLabel.Caption := 'Starting the service...';
    StartService;
    ShowTrayAtSignIn;
    InstallWebView;
  end;
end;

// ---- Uninstall --------------------------------------------------------------

function InitializeUninstall: Boolean;
begin
  Result := MayInterrupt(ExpandConstant('{app}\shadowvaultd.exe'), 'Stop it and uninstall ShadowVault?');
end;

// Every user can have a task that shows the tray icon at sign-in.
procedure DeleteTasks;
var
  Service, Folder, Tasks: Variant;
  I: Integer;
begin
  try
    Service := CreateOleObject('Schedule.Service');
    Service.Connect;
    Folder := Service.GetFolder('\' + TaskFolder);
    Tasks := Folder.GetTasks(1);
    for I := Tasks.Count downto 1 do
      Folder.DeleteTask(Tasks.Item(I).Name, 0);
    Service.GetFolder('\').DeleteFolder(TaskFolder, 0);
  except
    Log('Tray tasks: ' + GetExceptionMessage); // usually there are none
  end;
end;

procedure CurUninstallStepChanged(Step: TUninstallStep);
var
  Code: Integer;
begin
  case Step of
    usUninstall:
      begin
        // /DELETESETTINGS is for uninstalling without a user.
        DeleteSettings := (Pos('/DELETESETTINGS', Uppercase(GetCmdTail)) > 0) or (SuppressibleMsgBox('Also delete ShadowVault''s settings from this computer?' + #13#10#13#10 +
          'They include the backup jobs, the SSH key and the stored repository password. The backups on your server are not touched, ' +
          'but you need the repository password to use them.' + #13#10#13#10 + 'Choose No if you may install ShadowVault again.',
          mbConfirmation, MB_YESNO or MB_DEFBUTTON2, IDNO) = IDYES);

        CloseApp;
        if ServiceInstalled and (not Run(ExpandConstant('{app}\shadowvaultd.exe'), 'uninstall', Code) or (Code <> 0)) then
        begin
          SuppressibleMsgBox('The ShadowVault service could not be removed. Restart the computer and uninstall again.', mbError, MB_OK, IDOK);
          Abort;
        end;
        DeleteTasks;
      end;
    usPostUninstall:
      begin
        // The browser's cache of the app's window; it holds no settings.
        DelTree(ExpandConstant('{localappdata}\ShadowVault'), True, True, True);
        if DeleteSettings then
          DelTree(ExpandConstant('{commonappdata}\ShadowVault'), True, True, True);
      end;
  end;
end;
